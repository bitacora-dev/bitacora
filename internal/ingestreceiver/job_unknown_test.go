package ingestreceiver

import (
	"context"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
	"google.golang.org/protobuf/proto"
)

// wire encodes and decodes j, so each test reads exactly what the hub would
// read off the network.
func wire(t *testing.T, j *bitacorapb.Job) *bitacorapb.Job {
	t.Helper()
	raw, err := proto.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	out := new(bitacorapb.Job)
	if err := proto.Unmarshal(raw, out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestProtoToJob_UnknownKeepsAbsence(t *testing.T) {
	start := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	got := protoToJob(wire(t, &bitacorapb.Job{
		Id: "run-1", JobName: "copia-fotos-nocturna", HostId: "host-a", StartedAtMs: start.UnixMilli(),
		Status: "unknown", Trigger: schema.TriggerUnraidUserScripts, Schema: 1, ExplicitPresence: true,
	}))
	if got.Status != schema.JobUnknown || got.ExitCode != nil || !got.FinishedAt.IsZero() || got.DurationSecond != 0 {
		t.Fatalf("protoToJob = %+v, want unknown without end, exit code or duration", got)
	}
	if err := got.Validate(); err != nil {
		t.Fatalf("unknown without end must validate: %v", err)
	}

	withEnd := protoToJob(wire(t, &bitacorapb.Job{
		Id: "run-2", JobName: "copia-fotos-nocturna", HostId: "host-a", StartedAtMs: start.UnixMilli(),
		FinishedAtMs: proto.Int64(start.Add(time.Minute).UnixMilli()), FinishedAtApproximate: true,
		Status: "killed", Schema: 1, ExplicitPresence: true,
	}))
	if !withEnd.FinishedAt.Equal(start.Add(time.Minute)) || !withEnd.FinishedAtApproximate || withEnd.ExitCode != nil {
		t.Fatalf("protoToJob = %+v", withEnd)
	}

	zero := protoToJob(wire(t, &bitacorapb.Job{
		Id: "run-3", JobName: "rsync-ejemplo", HostId: "host-a", StartedAtMs: start.UnixMilli(),
		FinishedAtMs: proto.Int64(start.Add(time.Second).UnixMilli()), ExitCode: proto.Int32(0),
		Status: "success", Schema: 1, ExplicitPresence: true,
	}))
	if zero.ExitCode == nil || *zero.ExitCode != 0 {
		t.Fatalf("a present zero exit code must stay 0, got %v", zero.ExitCode)
	}
}

// An agent older than ADR-0034 sends plain proto3 fields: a zero exit code
// never reaches the wire and there is no explicit_presence. The hub must
// read it exactly as before, as exit code 0.
func TestProtoToJob_OlderAgentKeepsItsMeaning(t *testing.T) {
	start := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	got := protoToJob(wire(t, &bitacorapb.Job{
		Id: "run-old", JobName: "rsync-ejemplo", HostId: "host-a", StartedAtMs: start.UnixMilli(),
		FinishedAtMs: proto.Int64(start.Add(time.Second).UnixMilli()), Status: "success", Schema: 1,
	}))
	if got.ExitCode == nil || *got.ExitCode != 0 || !got.FinishedAt.Equal(start.Add(time.Second)) {
		t.Fatalf("older agent's job = %+v, want exit code 0 and its end time", got)
	}
	// A running job from an older agent carries the zero instant's millis.
	running := protoToJob(wire(t, &bitacorapb.Job{
		Id: "run-old-running", JobName: "rsync-ejemplo", HostId: "host-a", StartedAtMs: start.UnixMilli(),
		FinishedAtMs: proto.Int64(time.Time{}.UnixMilli()), Status: "running", Schema: 1,
	}))
	if err := running.Validate(); err != nil || !running.FinishedAt.IsZero() {
		t.Fatalf("older agent's running job = %+v, err = %v", running, err)
	}
}

// A newer agent talking to a hub that does not know a status value: the hub
// drops the job at validation and records the rejection. It never stores it,
// and therefore never shows it as a success. An older hub treats "unknown"
// this way; this hub treats any future value the same.
func TestReceiveBatch_StatusTheHubDoesNotKnowFailsSafe(t *testing.T) {
	events := newRelationalStore(t)
	logs, _ := newLogStore(t)
	jobs := &captureJobs{}
	r := New(newMetricStore(t), events, logs, WithInventoryUpserter(events), WithJobInserter(jobs))
	now := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	r.now = func() time.Time { return now }
	batch := &bitacorapb.Batch{BatchId: "b1", HostId: "host-a", Jobs: []*bitacorapb.Job{{
		Id: "future", JobName: "copia-fotos-nocturna", HostId: "host-a", StartedAtMs: now.Add(-time.Minute).UnixMilli(),
		FinishedAtMs: proto.Int64(now.UnixMilli()), Status: "a-status-from-the-future", Schema: 1, ExplicitPresence: true,
	}}}
	if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
		t.Fatalf("a rejected job must not fail the batch: %v", err)
	}
	if len(jobs.got) != 0 {
		t.Fatalf("a job with an unknown status value was stored: %+v", jobs.got)
	}
	got, err := events.ListEvents(context.Background(), now.Add(-time.Hour), now.Add(time.Hour), "host-a")
	if err != nil {
		t.Fatal(err)
	}
	rejected := false
	for _, e := range got {
		rejected = rejected || (e.Type == "ingest.validation_rejected" && e.Attrs["data_kind"] == "job")
	}
	if !rejected {
		t.Fatalf("expected a job validation rejection, got %+v", got)
	}
}

// What an older hub reads from a newer agent's unknown run: it ignores
// fields 14 and 15, so it sees 0 for the absent end time. Even a hub that
// tolerated the status would reject a job that ends before it starts, so
// the run is dropped, not stored as anything else.
func TestProtoToJob_OlderHubCannotReadUnknownAsAResult(t *testing.T) {
	start := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	onWire := wire(t, &bitacorapb.Job{
		Id: "run-1", JobName: "copia-fotos-nocturna", HostId: "host-a", StartedAtMs: start.UnixMilli(),
		Status: "unknown", Schema: 1, ExplicitPresence: true,
	})
	onWire.ExplicitPresence = false // what a hub unaware of field 15 sees
	legacy := protoToJob(onWire)
	if legacy.Status == schema.JobSuccess {
		t.Fatal("unknown must never read as success")
	}
	if !legacy.FinishedAt.Before(legacy.StartedAt) {
		t.Fatalf("an older hub would read finished_at %v; it must precede started_at so validation rejects it", legacy.FinishedAt)
	}
	if err := legacy.Validate(); err == nil {
		t.Fatal("the legacy reading of an unknown run must not validate")
	}
}
