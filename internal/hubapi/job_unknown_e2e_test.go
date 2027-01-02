package hubapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/agentbuffer"
	"github.com/bitacora-dev/bitacora/internal/ingestreceiver"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
	"google.golang.org/protobuf/proto"
)

// relationalBackend opens an empty store of the named backend. PostgreSQL
// gets its own schema so parallel packages sharing one database do not see
// each other's rows; it is skipped without BITACORA_TEST_POSTGRES_DSN.
func relationalBackend(t *testing.T, backend string) storage.Relational {
	t.Helper()
	if backend == "sqlite" {
		store, err := storage.NewSQLiteStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	dsn := os.Getenv("BITACORA_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("BITACORA_TEST_POSTGRES_DSN not set")
	}
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schemaName := fmt.Sprintf("job_unknown_test_%d", time.Now().UnixNano())
	if _, err := db.Exec("CREATE SCHEMA " + schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec("DROP SCHEMA " + schemaName + " CASCADE"); _ = db.Close() })
	uri, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	query := uri.Query()
	query.Set("search_path", schemaName)
	uri.RawQuery = query.Encode()
	store, err := storage.NewPostgresStore(uri.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// A run whose result is unknown (ADR-0034) goes agent → durable buffer →
// protobuf wire → ingest → database → API and comes out as it went in: no
// end time it never had, no exit code, never a success.
func TestJobUnknown_EndToEnd(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			store := relationalBackend(t, backend)
			ctx := context.Background()
			start := time.Now().UTC().Add(-time.Hour).Truncate(time.Millisecond)
			jobs := []schema.Job{
				{ID: "run-no-end", JobName: "copia-fotos-nocturna", StartedAt: start, Status: schema.JobUnknown, Trigger: schema.TriggerUnraidUserScripts},
				{ID: "run-end", JobName: "copia-fotos-nocturna", StartedAt: start.Add(time.Minute), FinishedAt: start.Add(2 * time.Minute), DurationSecond: 60, Status: schema.JobUnknown, Trigger: schema.TriggerUnraidUserScripts},
				{ID: "run-aborted", JobName: "copia-fotos-nocturna", StartedAt: start.Add(3 * time.Minute), FinishedAt: start.Add(4 * time.Minute), FinishedAtApproximate: true, Status: schema.JobKilled, Trigger: schema.TriggerUnraidUserScripts},
			}

			buffer, err := agentbuffer.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer buffer.Close()
			sink := agentbuffer.NewSink("host-a", buffer)
			for _, job := range jobs {
				if err := sink.AppendJob(job); err != nil {
					t.Fatal(err)
				}
			}
			receiver := ingestreceiver.New(nil, store, nil, ingestreceiver.WithJobInserter(store))
			send := func(ctx context.Context, items []agentbuffer.Item) error {
				raw, err := proto.Marshal(agentbuffer.ItemsToBatch("host-a", items))
				if err != nil {
					return err
				}
				batch := new(bitacorapb.Batch)
				if err := proto.Unmarshal(raw, batch); err != nil {
					return err
				}
				return receiver.ReceiveBatch(ctx, "host-a", batch)
			}
			if err := buffer.Backfill(ctx, send, agentbuffer.BackfillOptions{}); err != nil {
				t.Fatalf("backfill: %v", err)
			}

			srv := &Server{Metrics: &fakeMetrics{}, Events: &fakeEvents{}, Jobs: store, JobPoller: store}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/summary?host_id=host-a", nil))
			if rec.Code != http.StatusOK {
				t.Fatalf("summary: %d %s", rec.Code, rec.Body.String())
			}
			var summary struct {
				Jobs []map[string]any `json:"jobs"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &summary); err != nil {
				t.Fatal(err)
			}
			byID := map[string]map[string]any{}
			for _, j := range summary.Jobs {
				byID[j["id"].(string)] = j
			}
			if len(byID) != 3 {
				t.Fatalf("summary jobs = %v", summary.Jobs)
			}
			for _, id := range []string{"run-no-end", "run-end", "run-aborted"} {
				j := byID[id]
				if _, ok := j["exit_code"]; ok {
					t.Errorf("%s: exit_code must be absent, got %v", id, j["exit_code"])
				}
				if j["status"] == "success" {
					t.Errorf("%s: must never read as success", id)
				}
			}
			noEnd := byID["run-no-end"]
			if noEnd["status"] != "unknown" {
				t.Errorf("run-no-end status = %v", noEnd["status"])
			}
			for _, field := range []string{"finished_at", "duration_seconds", "finished_at_approximate"} {
				if _, ok := noEnd[field]; ok {
					t.Errorf("run-no-end: %s must be absent, got %v", field, noEnd[field])
				}
			}
			if byID["run-end"]["status"] != "unknown" || byID["run-end"]["finished_at"] == nil {
				t.Errorf("run-end = %v", byID["run-end"])
			}
			if byID["run-aborted"]["finished_at_approximate"] != true || byID["run-aborted"]["trigger"] != schema.TriggerUnraidUserScripts {
				t.Errorf("run-aborted = %v", byID["run-aborted"])
			}

			// The poll route treats an unknown run as complete: it will not move.
			rec = httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/jobs/run-no-end?host_id=host-a", nil))
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"complete":true`) || strings.Contains(rec.Body.String(), `"exit_code"`) {
				t.Fatalf("poll: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}
