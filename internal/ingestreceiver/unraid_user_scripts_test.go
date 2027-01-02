package ingestreceiver

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

func userScriptsProto(reported time.Time, header map[string]string, items ...*bitacorapb.InventoryItem) *bitacorapb.Inventory {
	return &bitacorapb.Inventory{HostId: "host-a", Kind: string(schema.InventoryUnraidUserScript), ReportedAtMs: reported.UnixMilli(), Schema: 1, Attrs: header, Items: items}
}

func userScriptProtoItem(id string, attrs map[string]string) *bitacorapb.InventoryItem {
	a := map[string]string{"source": schema.SourceUnraidUserScripts, "schedule_kind": schema.UserScriptScheduleDaily}
	for k, v := range attrs {
		a[k] = v
	}
	return &bitacorapb.InventoryItem{Id: id, Name: id, Attrs: a}
}

func rejectionsOf(t *testing.T, store interface {
	ListEvents(context.Context, time.Time, time.Time, string) ([]schema.Event, error)
}, now time.Time, kind string) []schema.Event {
	t.Helper()
	events, err := store.ListEvents(context.Background(), now.Add(-time.Minute), now.Add(time.Minute), "host-a")
	if err != nil {
		t.Fatal(err)
	}
	var out []schema.Event
	for _, e := range events {
		if e.Type == "ingest.validation_rejected" && e.Attrs["data_kind"] == kind {
			out = append(out, e)
		}
	}
	return out
}

// The hostile snapshot the review of PR #206 reproduced (30 items with
// 100 KB names, descriptions and schedules, unknown attributes and a bogus
// header) is rejected whole at ingest, and the good snapshot already stored
// stays (M1). The rejection event does not carry the hostile values.
func TestReceiveBatch_RejectsHostileUserScriptsSnapshot(t *testing.T) {
	store := newRelationalStore(t)
	logs, _ := newLogStore(t)
	r := New(newMetricStore(t), store, logs, WithInventoryUpserter(store))
	now := time.Now().UTC()
	r.now = func() time.Time { return now }

	good := userScriptsProto(now, nil, userScriptProtoItem("copia-fotos-nocturna", nil))
	receiveInventory(t, r, good)

	big := strings.Repeat("A", 100_000)
	var items []*bitacorapb.InventoryItem
	for i := 0; i < 30; i++ {
		it := userScriptProtoItem("script-"+string(rune('a'+i%26))+strings.Repeat("b", i), map[string]string{
			"description": big, "schedule_kind": "cron", "schedule": big, "argumentDefault": big,
		})
		it.Name = big
		items = append(items, it)
	}
	receiveInventory(t, r, userScriptsProto(now.Add(time.Second), map[string]string{"degraded": big, "extra": big}, items...))

	got, ok, err := store.GetInventory(context.Background(), "host-a", schema.InventoryUnraidUserScript)
	if err != nil || !ok || len(got.Items) != 1 || got.Items[0].ID != "copia-fotos-nocturna" {
		t.Fatalf("the hostile snapshot replaced the good one: ok=%v err=%v items=%d", ok, err, len(got.Items))
	}
	rejected := rejectionsOf(t, store, now, "inventory")
	if len(rejected) == 0 {
		t.Fatal("no validation rejection recorded for the hostile snapshot")
	}
	for _, e := range rejected {
		if strings.Contains(e.Attrs["reason"], "AAAA") || len(e.Attrs["reason"]) > 1024 {
			t.Fatalf("the rejection echoes hostile content: %d bytes", len(e.Attrs["reason"]))
		}
	}
}

// Only the known header key reaches the store, even from a snapshot that
// passed validation through a path that did not check it.
func TestUpsertInventory_UserScriptsStoresOnlyDegraded(t *testing.T) {
	store := newRelationalStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond)
	inv := schema.Inventory{HostID: "host-a", Kind: schema.InventoryUnraidUserScript, ReportedAt: now, Schema: 1,
		Attrs: schema.Labels{"degraded": "invalid_id", "hostname": "nas-ejemplo"},
		Items: []schema.InventoryItem{{ID: "copia-fotos-nocturna", Name: "copia-fotos-nocturna"}}}
	if err := store.UpsertInventory(context.Background(), inv); err != nil {
		t.Fatal(err)
	}
	got, ok, err := store.GetInventory(context.Background(), "host-a", schema.InventoryUnraidUserScript)
	if err != nil || !ok {
		t.Fatalf("GetInventory: ok=%v err=%v", ok, err)
	}
	if len(got.Attrs) != 1 || got.Attrs["degraded"] != "invalid_id" {
		t.Fatalf("stored header = %v, want only degraded", got.Attrs)
	}
}

// A User Scripts run that starts years ahead of the hub clock is rejected at
// ingest (review of PR #206, S2); one within the skew is stored.
func TestReceiveBatch_RejectsUserScriptRunFromTheFuture(t *testing.T) {
	store := newRelationalStore(t)
	logs, _ := newLogStore(t)
	r := New(newMetricStore(t), store, logs, WithInventoryUpserter(store), WithJobInserter(store))
	now := time.Now().UTC().Truncate(time.Millisecond)
	r.now = func() time.Time { return now }

	job := func(id string, start time.Time) *bitacorapb.Job {
		return &bitacorapb.Job{Id: id, JobName: "copia-fotos-nocturna", HostId: "host-a", StartedAtMs: start.UnixMilli(),
			Status: "unknown", Trigger: schema.TriggerUnraidUserScripts, Schema: 1, ExplicitPresence: true}
	}
	batch := &bitacorapb.Batch{BatchId: "b1", HostId: "host-a", Jobs: []*bitacorapb.Job{
		job("unraid-us-future", time.Date(2099, 12, 31, 23, 59, 1, 0, time.UTC)),
		job("unraid-us-now", now.Add(time.Minute)),
	}}
	if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
		t.Fatal(err)
	}
	jobs, err := store.ListJobs(context.Background(), now.Add(-time.Hour), time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC), "host-a")
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != "unraid-us-now" {
		t.Fatalf("stored jobs = %+v, want only the run within the skew", jobs)
	}
	if len(rejectionsOf(t, store, now, "job")) == 0 {
		t.Fatal("no validation rejection recorded for the 2099 run")
	}
}
