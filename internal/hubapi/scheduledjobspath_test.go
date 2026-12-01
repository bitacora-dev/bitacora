package hubapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/agentbuffer"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/collector/scheduledjobs"
	"github.com/bitacora-dev/bitacora/internal/hubapi"
	"github.com/bitacora-dev/bitacora/internal/metricstore"
	"github.com/bitacora-dev/bitacora/internal/schedule"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
)

// TestScheduledJobsPath runs the real scheduledjobs collector through the real
// sink and buffer into the real SQLite store and reads the evaluation back
// through the real summary handler, so a declaration the schema rejects, a
// kind the store cannot hold, or a run older than the recent-jobs page would
// fail here instead of in production (ADR-0030).
func TestScheduledJobsPath(t *testing.T) {
	dir := t.TempDir()
	declFile := filepath.Join(dir, "scheduled-jobs.yaml")
	decl := "scheduled_jobs:\n" +
		"  - {job: nightly-backup, every: 24h, grace: 6h}\n" +
		"  - {job: weekly-offsite, every: 168h, grace: 12h}\n" +
		"  - {job: never-started, every: 24h, grace: 1h}\n"
	if err := os.WriteFile(declFile, []byte(decl), 0o644); err != nil {
		t.Fatal(err)
	}

	buffer, err := agentbuffer.Open(filepath.Join(dir, "spool"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { buffer.Close() })
	sink := agentbuffer.NewSink("host-a", buffer)
	c := scheduledjobs.New()
	if err := c.Init(context.Background(), collector.Config{scheduledjobs.ConfigKey: declFile}, &collector.HostInfo{ID: "host-a"}); err != nil {
		t.Fatal(err)
	}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}

	store, err := storage.NewSQLiteStore(filepath.Join(dir, "hub"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	if err := buffer.Backfill(ctx, func(ctx context.Context, items []agentbuffer.Item) error {
		for _, item := range items {
			if item.Inventory != nil {
				if err := store.UpsertInventory(ctx, *item.Inventory); err != nil {
					return err
				}
			}
		}
		return nil
	}, agentbuffer.BackfillOptions{}); err != nil {
		t.Fatalf("draining buffer: %v", err)
	}

	now := time.Now()
	insert := func(id, name string, started time.Time, status schema.JobStatus) {
		t.Helper()
		j := schema.Job{ID: id, JobName: name, HostID: "host-a", StartedAt: started, FinishedAt: started.Add(time.Minute), DurationSecond: 60, Status: status, Schema: schema.CurrentSchemaVersion}
		if err := store.InsertJob(ctx, j); err != nil {
			t.Fatal(err)
		}
	}
	// The weekly run is older than the 50 newest rows below: only the
	// per-name lookup can find it.
	insert("weekly", "weekly-offsite", now.Add(-48*time.Hour), schema.JobSuccess)
	insert("nightly-old", "nightly-backup", now.Add(-5*24*time.Hour), schema.JobSuccess)
	insert("nightly-new", "nightly-backup", now.Add(-5*24*time.Hour+time.Hour), schema.JobFailed)
	for i := 0; i < 60; i++ {
		insert("noise-"+time.Duration(i).String(), "package-refresh", now.Add(-time.Duration(i+1)*time.Minute), schema.JobSuccess)
	}

	metrics, err := metricstore.Open(t.TempDir(), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { metrics.Close() })
	srv := &hubapi.Server{Metrics: metrics, Events: noEvents{}, Jobs: store, Inventories: store}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/summary?host_id=host-a&window=1h", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var summary hubapi.Summary
	if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
		t.Fatal(err)
	}

	got := map[string]schedule.Evaluation{}
	var order []string
	for _, e := range summary.ScheduledJobs {
		got[e.Job] = e
		order = append(order, e.Job)
	}
	if e := got["nightly-backup"]; e.State != schedule.StateOverdue || e.LastStatus != schema.JobFailed || e.EverySeconds != 86400 || e.OverdueSeconds < 3*86400 {
		t.Errorf("nightly-backup = %+v; want overdue, last failed, referenced to the newest run", e)
	}
	if e := got["weekly-offsite"]; e.State != schedule.StateOnTime || e.LastStatus != schema.JobSuccess {
		t.Errorf("weekly-offsite = %+v; want on time (its run is older than the recent page)", e)
	}
	if e := got["never-started"]; e.State != schedule.StateNeverRun || e.LastStartedAt != nil {
		t.Errorf("never-started = %+v", e)
	}
	if e := got["package-refresh"]; e.State != schedule.StateUndeclared {
		t.Errorf("package-refresh = %+v; want undeclared", e)
	}
	if len(order) != 4 || order[0] != "nightly-backup" || order[1] != "never-started" {
		t.Errorf("order = %v; want overdue first, then never run", order)
	}
}

func TestScheduledJobsPath_NoDeclarationIsAnEmptyList(t *testing.T) {
	store, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	metrics, err := metricstore.Open(t.TempDir(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { metrics.Close() })
	srv := &hubapi.Server{Metrics: metrics, Events: noEvents{}, Jobs: store, Inventories: store}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/summary?host_id=host-a&window=1h", nil))
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if string(raw["scheduled_jobs"]) != "[]" {
		t.Fatalf("scheduled_jobs = %s; want []", raw["scheduled_jobs"])
	}
}
