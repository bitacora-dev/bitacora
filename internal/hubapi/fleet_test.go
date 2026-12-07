package hubapi

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"

	"encoding/json"
	"github.com/bitacora-dev/bitacora/internal/storage"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
	"github.com/bitacora-dev/bitacora/internal/metricstore"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/prometheus/prometheus/model/labels"
)

func TestFleetScopeMissingAndOrdering(t *testing.T) {
	now := time.Now().UTC()
	srv := scopedTestServer(fakeHumanIdentity{identity: localOperator}, assignedScopes{localOperator.Subject: {Hosts: map[string]hubauth.HostCapabilities{"a": {View: true}, "b": {View: true}}}})
	srv.Metrics = &fakeMetrics{samples: map[string][]metricstore.Sample{"bitacora_cpu_usage_ratio": {{Labels: map[string]string{"host_id": "a", "cpu": "total"}, Timestamp: now, Value: 0.5}, {Labels: map[string]string{"host_id": "b", "cpu": "total"}, Timestamp: now.Add(-time.Hour), Value: 0.2}}}}
	srv.HostRecords = &fakeHostRecords{hosts: []schema.Host{{ID: "a", LastSeenAt: now}, {ID: "b", LastSeenAt: now.Add(-time.Hour)}, {ID: "private", LastSeenAt: now}}}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/fleet", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var result []map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if len(result) != 2 || result[0]["id"] != "b" || result[1]["id"] != "a" {
		t.Fatalf("scope or order: %#v", result)
	}
	if _, ok := result[0]["memory_percent"]; ok {
		t.Fatalf("missing memory must be absent: %#v", result[0])
	}
}

func TestFleetWithRelationalBackends(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			var store storage.Relational
			var err error
			if backend == "sqlite" {
				store, err = storage.NewSQLiteStore(t.TempDir())
			} else {
				dsn := os.Getenv("BITACORA_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("BITACORA_TEST_POSTGRES_DSN not set")
				}
				db, openErr := sql.Open("pgx", dsn)
				if openErr != nil {
					t.Fatal(openErr)
				}
				schemaName := fmt.Sprintf("fleet_test_%d", time.Now().UnixNano())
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
				store, err = storage.NewPostgresStore(uri.String())
			}
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			ctx := context.Background()
			now := time.Now().UTC()
			for _, id := range []string{"online", "clean", "offline", "private"} {
				if err := store.CreateHost(ctx, id, id); err != nil {
					t.Fatal(err)
				}
			}
			inv := schema.Inventory{HostID: "online", Kind: schema.InventoryPackageUpdate, ReportedAt: now, Schema: 1, Items: []schema.InventoryItem{{ID: "update", Name: "update"}}}
			if err := store.UpsertInventory(ctx, inv); err != nil {
				t.Fatal(err)
			}
			for kind, items := range map[schema.InventoryKind][]schema.InventoryItem{
				schema.InventorySystemdService: {{ID: "bad.service", Name: "bad.service", Attrs: schema.Labels{"active_state": "failed"}}},
				schema.InventoryScheduledJob:   {{ID: "backup", Name: "backup", Attrs: schema.Labels{"every_seconds": "3600", "grace_seconds": "0"}}},
				schema.InventoryDisk:           {{ID: "disk", Name: "disk", Attrs: schema.Labels{"device": "/dev/sda", "smart_status": "failed", "capacity_bytes": "100", "used_bytes": "40"}}},
			} {
				if err := store.UpsertInventory(ctx, schema.Inventory{HostID: "online", Kind: kind, ReportedAt: now, Schema: 1, Items: items}); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.InsertEvent(ctx, schema.Event{ID: "warning", HostID: "online", TS: now, Source: "test", Type: "test.warning", Severity: schema.SeverityWarn, Title: "warning", Schema: 1}); err != nil {
				t.Fatal(err)
			}
			srv := &Server{HostRecords: store, Inventories: store, Jobs: store, Events: store, Metrics: &fakeMetrics{samples: map[string][]metricstore.Sample{"bitacora_cpu_usage_ratio": {{Labels: map[string]string{"host_id": "online", "cpu": "total"}, Timestamp: now.Add(-time.Second), Value: .2}, {Labels: map[string]string{"host_id": "offline", "cpu": "total"}, Timestamp: now.Add(-time.Hour), Value: .3}, {Labels: map[string]string{"host_id": "clean", "cpu": "total"}, Timestamp: now.Add(-time.Second), Value: .1}}}}, Humans: fakeHumanIdentity{identity: localOperator}, HostScopes: assignedScopes{localOperator.Subject: {Hosts: map[string]hubauth.HostCapabilities{"online": {View: true}, "offline": {View: true}, "clean": {View: true}}}}}
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/fleet", nil))
			if rec.Code != 200 {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			var got []fleetHost
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if len(got) != 3 || got[0].ID != "offline" || got[1].ID != "online" || got[2].ID != "clean" {
				t.Fatalf("scope/order: %+v", got)
			}
			if got[0].Memory != nil || got[1].Updates == nil || *got[1].Updates != 1 || got[1].Events == nil || *got[1].Events != 1 || got[1].Jobs == nil || *got[1].Jobs != 1 || got[1].Services == nil || *got[1].Services != 1 || got[1].Disks == nil || *got[1].Disks != 1 || got[1].Storage == nil || *got[1].Storage != 40 {
				t.Fatalf("missing/counts: %+v", got)
			}
		})
	}
}

func BenchmarkFleetTwentyHosts(b *testing.B) {
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	db, err := storage.NewSQLiteStore(b.TempDir())
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	metrics, err := metricstore.Open(b.TempDir(), 7*24*time.Hour)
	if err != nil {
		b.Fatal(err)
	}
	defer metrics.Close()
	for host := 0; host < 20; host++ {
		id := fmt.Sprintf("host-%02d", host)
		if err := db.CreateHost(ctx, id, id); err != nil {
			b.Fatal(err)
		}
		for _, kind := range []schema.InventoryKind{schema.InventoryPackageUpdate, schema.InventoryDisk, schema.InventoryScheduledJob, schema.InventorySystemdService, schema.InventoryHardwareIdentity} {
			if err := db.UpsertInventory(ctx, schema.Inventory{HostID: id, Kind: kind, ReportedAt: now, Schema: 1, Items: []schema.InventoryItem{{ID: "item", Name: "item"}}}); err != nil {
				b.Fatal(err)
			}
		}
		for job := 0; job < 10; job++ {
			if err := db.InsertJob(ctx, schema.Job{ID: fmt.Sprintf("%s-job-%d", id, job), HostID: id, JobName: "backup", StartedAt: now.Add(-time.Duration(job+1) * time.Hour), FinishedAt: now.Add(-time.Duration(job+1)*time.Hour + time.Second), DurationSecond: 1, Status: schema.JobSuccess, Schema: 1}); err != nil {
				b.Fatal(err)
			}
		}
		for point := 0; point < 60; point++ {
			for _, name := range []string{"bitacora_cpu_usage_ratio", "bitacora_memory_used_ratio", "bitacora_host_uptime_seconds"} {
				if err := metrics.Append(ctx, schema.Metric{Name: name, HostID: id, Labels: schema.Labels{"cpu": "total"}, Timestamp: now.Add(time.Duration(point-60) * 10 * time.Second), Value: .5}); err != nil {
					b.Fatal(err)
				}
			}
		}
	}
	srv := (&Server{HostRecords: db, Inventories: db, Jobs: db, Events: db, Metrics: metrics}).Handler()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/fleet", nil))
		if rec.Code != 200 {
			b.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
	}
}

func TestFleetUsesMemoryBytesWhenRatioMissing(t *testing.T) {
	now := time.Now()
	srv := &Server{HostRecords: &fakeHostRecords{hosts: []schema.Host{{ID: "a"}}}, Metrics: &fakeMetrics{samples: map[string][]metricstore.Sample{"bitacora_memory_total_bytes": {{Labels: map[string]string{"host_id": "a"}, Timestamp: now, Value: 100}}, "bitacora_memory_available_bytes": {{Labels: map[string]string{"host_id": "a"}, Timestamp: now, Value: 25}}}}}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/fleet", nil))
	var got []fleetHost
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Memory == nil || *got[0].Memory != 75 {
		t.Fatalf("memory: %+v", got)
	}
}

func TestFleetStorageDeduplicatesMountsAndZFSFreeSpace(t *testing.T) {
	h := fleetHost{}
	inv := schema.Inventory{Kind: schema.InventoryDisk, Items: []schema.InventoryItem{
		{ID: "root", Attrs: schema.Labels{"device": "/dev/a", "fs_id": "a", "capacity_bytes": "100", "used_bytes": "40", "smart_status": "passed"}},
		{ID: "bind", Attrs: schema.Labels{"device": "/dev/a", "fs_id": "a", "capacity_bytes": "100", "used_bytes": "40", "smart_status": "passed"}},
		{ID: "dataset1", Attrs: schema.Labels{"device": "pool/data", "fs_id": "z1", "array_type": "storage.zfs", "array_level": "pool", "used_bytes": "100", "capacity_bytes": "300", "available_bytes": "200", "smart_status": "passed"}},
		{ID: "dataset2", Attrs: schema.Labels{"device": "pool/media", "fs_id": "z2", "array_type": "storage.zfs", "array_level": "pool", "used_bytes": "100", "capacity_bytes": "300", "available_bytes": "200", "smart_status": "passed"}},
	}}
	fleetApplyInventory(&h, inv, nil, false, time.Now())
	if h.Storage == nil || *h.Storage != 48 {
		t.Fatalf("storage=%v, want 48%% (240/500)", h.Storage)
	}
	if h.Disks == nil || *h.Disks != 0 {
		t.Fatalf("disks=%v", h.Disks)
	}
}

func TestFleetCountsOnlyDeclaredScheduledJobs(t *testing.T) {
	now := time.Now()
	h := fleetHost{}
	inv := schema.Inventory{Kind: schema.InventoryScheduledJob, Items: []schema.InventoryItem{{ID: "backup", Attrs: schema.Labels{"every_seconds": "3600", "grace_seconds": "0"}}}}
	jobs := []schema.Job{{JobName: "backup", StartedAt: now, Status: schema.JobSuccess}, {JobName: "manual", StartedAt: now, Status: schema.JobFailed}}
	fleetApplyInventory(&h, inv, jobs, true, now)
	if h.Jobs == nil || *h.Jobs != 0 {
		t.Fatalf("scheduled attention=%v, want zero for failed undeclared job", h.Jobs)
	}
}

func TestFleetDiskUnknownDoesNotNeedAttention(t *testing.T) {
	h := fleetHost{}
	fleetApplyInventory(&h, schema.Inventory{Kind: schema.InventoryDisk, Items: []schema.InventoryItem{{ID: "unknown"}, {ID: "failed", Attrs: schema.Labels{"smart_status": "failed"}}}}, nil, false, time.Now())
	if h.Disks == nil || *h.Disks != 1 {
		t.Fatalf("disks = %v, want 1", h.Disks)
	}
}

func TestFleetReturnsHostsWhenMetricsUnavailable(t *testing.T) {
	srv := &Server{HostRecords: &fakeHostRecords{hosts: []schema.Host{{ID: "host"}}}}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/fleet", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var got []fleetHost
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != 1 || got[0].CPU != nil {
		t.Fatalf("hosts: %+v, error: %v", got, err)
	}
}

type brokenFleetMetrics struct{ fakeMetrics }

func (b *brokenFleetMetrics) QueryLatest(context.Context, string, time.Time, time.Time, ...*labels.Matcher) ([]metricstore.Sample, error) {
	return nil, fmt.Errorf("metric store unavailable")
}

func TestFleetReturnsHostsWhenMetricsFail(t *testing.T) {
	srv := &Server{HostRecords: &fakeHostRecords{hosts: []schema.Host{{ID: "host"}}}, Metrics: &brokenFleetMetrics{}}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/fleet", nil))
	var got []fleetHost
	if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != 200 || err != nil || len(got) != 1 || got[0].CPU != nil {
		t.Fatalf("status %d hosts %+v err %v", rec.Code, got, err)
	}
}

func TestFleetRealLatestMetrics(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)
	metrics, err := metricstore.Open(t.TempDir(), 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	defer metrics.Close()
	if err := metrics.Append(context.Background(), schema.Metric{Name: "bitacora_cpu_usage_ratio", HostID: "host", Labels: schema.Labels{"cpu": "total"}, Timestamp: now, Value: .5}); err != nil {
		t.Fatal(err)
	}
	srv := &Server{HostRecords: &fakeHostRecords{hosts: []schema.Host{{ID: "host"}}}, Metrics: metrics}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/fleet", nil))
	var got []fleetHost
	if err := json.Unmarshal(rec.Body.Bytes(), &got); rec.Code != 200 || err != nil || len(got) != 1 || got[0].CPU == nil || *got[0].CPU != 50 {
		t.Fatalf("status %d hosts %+v err %v", rec.Code, got, err)
	}
}

func TestFleetReportingUsesOneMinuteThreshold(t *testing.T) {
	now := time.Now().UTC()
	srv := &Server{HostRecords: &fakeHostRecords{hosts: []schema.Host{{ID: "host"}}}, Metrics: &fakeMetrics{samples: map[string][]metricstore.Sample{"bitacora_cpu_usage_ratio": {{Labels: map[string]string{"host_id": "host", "cpu": "total"}, Timestamp: now.Add(-3 * time.Minute), Value: .5}}}}}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/fleet", nil))
	var got []fleetHost
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || len(got) != 1 || got[0].Reporting != "stale" {
		t.Fatalf("got %+v, error %v", got, err)
	}
}
