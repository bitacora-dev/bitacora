package agentbuffer

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
	"google.golang.org/protobuf/proto"
)

// A run whose result is unknown (ADR-0034) crosses the durable buffer and
// the wire without gaining an end time or an exit code it never had.
func TestJobUnknown_SurvivesBufferRestartAndWire(t *testing.T) {
	dir := t.TempDir()
	buffer, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	withoutEnd := schema.Job{ID: "run-no-end", JobName: "copia-fotos-nocturna", StartedAt: start, Status: schema.JobUnknown, Trigger: schema.TriggerUnraidUserScripts}
	withEnd := schema.Job{ID: "run-end", JobName: "copia-fotos-nocturna", StartedAt: start, FinishedAt: start.Add(time.Minute), DurationSecond: 60, Status: schema.JobUnknown, Trigger: schema.TriggerUnraidUserScripts}
	aborted := schema.Job{ID: "run-aborted", JobName: "copia-fotos-nocturna", StartedAt: start, FinishedAt: start.Add(2 * time.Minute), FinishedAtApproximate: true, Status: schema.JobKilled, Trigger: schema.TriggerUnraidUserScripts}
	success := schema.Job{ID: "run-ok", JobName: "rsync-ejemplo", StartedAt: start, FinishedAt: start.Add(time.Second), Status: schema.JobSuccess, ExitCode: schema.KnownExitCode(0)}

	sink := NewSink("host-a", buffer)
	for _, job := range []schema.Job{withoutEnd, withEnd, aborted, success} {
		if err := sink.AppendJob(job); err != nil {
			t.Fatalf("AppendJob(%s): %v", job.ID, err)
		}
	}
	if err := buffer.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	items, err := reopened.oldestItems(10)
	if err != nil || len(items) != 4 {
		t.Fatalf("items = %+v, err = %v", items, err)
	}
	for _, it := range items {
		if it.TS.IsZero() {
			t.Fatalf("buffered job %s has no event time", it.Job.ID)
		}
		if it.Job.ID == withoutEnd.ID {
			if !it.TS.Equal(start) {
				t.Fatalf("a job without an end is buffered at its start, got %v", it.TS)
			}
			if it.Job.ExitCode != nil || !it.Job.FinishedAt.IsZero() || it.Job.Status != schema.JobUnknown {
				t.Fatalf("buffer changed the job: %+v", it.Job)
			}
		}
	}

	raw, err := proto.Marshal(ItemsToBatch("host-a", items))
	if err != nil {
		t.Fatal(err)
	}
	batch := new(bitacorapb.Batch)
	if err := proto.Unmarshal(raw, batch); err != nil {
		t.Fatal(err)
	}
	got := map[string]*bitacorapb.Job{}
	for _, j := range batch.GetJobs() {
		if !j.GetExplicitPresence() {
			t.Fatalf("job %s: a new sender must mark explicit presence", j.GetId())
		}
		got[j.GetId()] = j
	}
	if j := got[withoutEnd.ID]; j.FinishedAtMs != nil || j.ExitCode != nil || j.GetStatus() != "unknown" {
		t.Fatalf("unknown without end on the wire: %+v", j)
	}
	if j := got[withEnd.ID]; j.FinishedAtMs == nil || j.GetFinishedAtMs() != withEnd.FinishedAt.UnixMilli() || j.ExitCode != nil {
		t.Fatalf("unknown with end on the wire: %+v", j)
	}
	if j := got[aborted.ID]; !j.GetFinishedAtApproximate() || j.ExitCode != nil || j.GetStatus() != "killed" {
		t.Fatalf("aborted run on the wire: %+v", j)
	}
	if j := got[success.ID]; j.ExitCode == nil || j.GetExitCode() != 0 {
		t.Fatalf("a known zero exit code must be sent with presence: %+v", j)
	}
}
