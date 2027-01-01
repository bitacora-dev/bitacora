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
	"sync"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/metricstore"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
)

const stopsHost = "host-quarry-01"

func collectorDisabledEvent(id, collectorName, stage string, ts time.Time) schema.Event {
	attrs := schema.Labels{"collector": collectorName, "reason": "exceeded its 5s timeout 3 times in a row"}
	if stage != "" {
		attrs["stage"] = stage
	}
	return schema.Event{
		ID: id, TS: ts, HostID: stopsHost, Source: "agent", Type: "agent.collector_disabled",
		Severity: schema.SeverityWarn, Title: fmt.Sprintf("collector %q disabled", collectorName),
		Attrs: attrs, Schema: schema.CurrentSchemaVersion,
	}
}

func collectorRecoveredEvent(id, collectorName string, ts time.Time) schema.Event {
	return schema.Event{
		ID: id, TS: ts, HostID: stopsHost, Source: "agent", Type: "agent.collector_recovered",
		Severity: schema.SeverityInfo, Title: fmt.Sprintf("collector %q recovered", collectorName),
		Attrs: schema.Labels{"collector": collectorName, "retried": "true"}, Schema: schema.CurrentSchemaVersion,
	}
}

func cpuSample(ts time.Time) metricstore.Sample {
	return metricstore.Sample{Labels: map[string]string{"host_id": stopsHost, "cpu": "total"}, Timestamp: ts, Value: 0.4}
}

func diskSample(ts time.Time) metricstore.Sample {
	return metricstore.Sample{Labels: map[string]string{"host_id": stopsHost, "device": "sda"}, Timestamp: ts, Value: 4096}
}

func summaryStops(t *testing.T, srv *Server) []CollectorStop {
	t.Helper()
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/summary?host_id="+stopsHost, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	field, ok := raw["collector_stops"]
	if !ok || string(field) == "null" {
		t.Fatalf("collector_stops must always be a list, got %s", field)
	}
	var stops []CollectorStop
	if err := json.Unmarshal(field, &stops); err != nil {
		t.Fatal(err)
	}
	return stops
}

func stopsByCollector(stops []CollectorStop) map[string]CollectorStop {
	out := map[string]CollectorStop{}
	for _, s := range stops {
		out[s.Collector] = s
	}
	return out
}

func TestSummaryCollectorStops(t *testing.T) {
	now := time.Now().UTC()
	twoDaysAgo := now.Add(-48 * time.Hour)

	cases := []struct {
		name    string
		samples map[string][]metricstore.Sample
		events  []schema.Event
		want    []string
	}{
		{
			name: "no events means no stops",
			want: nil,
		},
		{
			name: "cpu and diskio stopped at runtime two days ago and silent since",
			samples: map[string][]metricstore.Sample{
				"bitacora_cpu_usage_ratio":       {cpuSample(twoDaysAgo.Add(-10 * time.Second))},
				"bitacora_disk_read_bytes_total": {diskSample(twoDaysAgo.Add(-10 * time.Second))},
			},
			events: []schema.Event{
				collectorDisabledEvent("e-cpu", "cpu", "runtime", twoDaysAgo),
				collectorDisabledEvent("e-disk", "diskio", "runtime", twoDaysAgo.Add(time.Second)),
			},
			want: []string{"cpu", "diskio"},
		},
		{
			name:   "a start-up disable (missing capability) is not a runtime stop",
			events: []schema.Event{collectorDisabledEvent("e-cap", "smart", "startup", twoDaysAgo)},
			want:   nil,
		},
		{
			name:   "a start-up disable from an agent older than the stage attribute is not a runtime stop",
			events: []schema.Event{collectorDisabledEvent("e-old", "smart", "", twoDaysAgo)},
			want:   nil,
		},
		{
			name: "an agent restart after the stop supersedes it",
			events: []schema.Event{
				collectorDisabledEvent("e-cpu", "cpu", "runtime", twoDaysAgo),
				// Every agent start re-emits its start-up disables.
				collectorDisabledEvent("e-cap", "smart", "startup", twoDaysAgo.Add(time.Hour)),
			},
			want: nil,
		},
		{
			name: "an agent start clears an unmapped collector stop",
			events: []schema.Event{
				collectorDisabledEvent("e-hwmon", "hwmon", "runtime", twoDaysAgo),
				{ID: "e-start", HostID: stopsHost, Type: "agent.started", TS: twoDaysAgo.Add(time.Hour)},
			},
			want: nil,
		},
		{
			name: "samples after the stop mean the collector is running again",
			samples: map[string][]metricstore.Sample{
				"bitacora_cpu_usage_ratio": {cpuSample(now.Add(-30 * time.Second))},
			},
			events: []schema.Event{collectorDisabledEvent("e-cpu", "cpu", "runtime", twoDaysAgo)},
			want:   nil,
		},
		{
			name: "a collector without a mapped metric is reported from its events alone",
			events: []schema.Event{
				collectorDisabledEvent("e-hwmon", "hwmon", "runtime", twoDaysAgo),
			},
			want: []string{"hwmon"},
		},
		{
			name: "a recovery after the stop (a successful retry) clears it",
			events: []schema.Event{
				collectorDisabledEvent("e-hwmon", "hwmon", "runtime", twoDaysAgo),
				collectorRecoveredEvent("e-back", "hwmon", twoDaysAgo.Add(5*time.Minute)),
			},
			want: nil,
		},
		{
			name: "a recovery older than the stop does not clear it",
			events: []schema.Event{
				collectorRecoveredEvent("e-back", "hwmon", twoDaysAgo.Add(-time.Hour)),
				collectorDisabledEvent("e-hwmon", "hwmon", "runtime", twoDaysAgo),
			},
			want: []string{"hwmon"},
		},
		{
			name: "another collector's recovery does not clear the stop",
			events: []schema.Event{
				collectorDisabledEvent("e-hwmon", "hwmon", "runtime", twoDaysAgo),
				collectorRecoveredEvent("e-back", "journald", twoDaysAgo.Add(time.Hour)),
			},
			want: []string{"hwmon"},
		},
		{
			name: "a stop after a recovery stands",
			events: []schema.Event{
				collectorDisabledEvent("e-hwmon-1", "hwmon", "runtime", twoDaysAgo),
				collectorRecoveredEvent("e-back", "hwmon", twoDaysAgo.Add(5*time.Minute)),
				collectorDisabledEvent("e-hwmon-2", "hwmon", "runtime", twoDaysAgo.Add(6*time.Minute)),
			},
			want: []string{"hwmon"},
		},
		{
			name: "a stop older than the lookback is not reported",
			events: []schema.Event{
				collectorDisabledEvent("e-cpu", "cpu", "runtime", now.Add(-40*24*time.Hour)),
			},
			want: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{Metrics: &fakeMetrics{samples: tc.samples}, Events: &fakeEvents{events: tc.events}}
			got := stopsByCollector(summaryStops(t, srv))
			if len(got) != len(tc.want) {
				t.Fatalf("stops = %+v, want collectors %v", got, tc.want)
			}
			for _, name := range tc.want {
				if _, ok := got[name]; !ok {
					t.Errorf("missing stop for %s in %+v", name, got)
				}
			}
		})
	}
}

func TestSummaryCollectorStops_CarriesSinceAndReason(t *testing.T) {
	now := time.Now().UTC()
	at := now.Add(-48 * time.Hour).Truncate(time.Millisecond)
	srv := &Server{
		Metrics: &fakeMetrics{},
		Events:  &fakeEvents{events: []schema.Event{collectorDisabledEvent("e-cpu", "cpu", "runtime", at)}},
	}
	stops := summaryStops(t, srv)
	if len(stops) != 1 {
		t.Fatalf("stops = %+v", stops)
	}
	if !stops[0].Since.Equal(at) {
		t.Errorf("since = %s, want %s", stops[0].Since, at)
	}
	if stops[0].Reason != "exceeded its 5s timeout 3 times in a row" {
		t.Errorf("reason = %q", stops[0].Reason)
	}
}

func TestSummaryCollectorStops_CarriesTheNextRetry(t *testing.T) {
	now := time.Now().UTC()
	at := now.Add(-3 * time.Minute).Truncate(time.Second)
	retryAt := at.Add(5 * time.Minute)
	withRetry := collectorDisabledEvent("e-cpu", "cpu", "runtime", at)
	withRetry.Attrs["next_retry"] = retryAt.Format(time.RFC3339)
	malformed := collectorDisabledEvent("e-disk", "diskio", "runtime", at)
	malformed.Attrs["next_retry"] = "soon"
	legacy := collectorDisabledEvent("e-hwmon", "hwmon", "runtime", at)
	srv := &Server{Metrics: &fakeMetrics{}, Events: &fakeEvents{events: []schema.Event{withRetry, malformed, legacy}}}

	got := stopsByCollector(summaryStops(t, srv))
	if cpu := got["cpu"]; cpu.RetryAt == nil || !cpu.RetryAt.Equal(retryAt) {
		t.Errorf("cpu retry_at = %v, want %s", cpu.RetryAt, retryAt)
	}
	if disk := got["diskio"]; disk.RetryAt != nil {
		t.Errorf("diskio retry_at = %v, want none for a malformed value", disk.RetryAt)
	}
	if hwmon := got["hwmon"]; hwmon.RetryAt != nil {
		t.Errorf("hwmon retry_at = %v, want none for an agent that does not retry", hwmon.RetryAt)
	}

	// The JSON field is omitted, not null, when there is no retry.
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/summary?host_id="+stopsHost, nil))
	var body struct {
		Stops []map[string]any `json:"collector_stops"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, stop := range body.Stops {
		_, has := stop["retry_at"]
		if want := stop["collector"] == "cpu"; has != want {
			t.Errorf("%v: retry_at present = %v, want %v", stop["collector"], has, want)
		}
	}
}

// openRelationalBackend opens a real store: SQLite always, PostgreSQL when
// BITACORA_TEST_POSTGRES_DSN is set (CI), in a throwaway schema.
func openRelationalBackend(t *testing.T, backend string) storage.Relational {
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
	schemaName := fmt.Sprintf("collector_stops_test_%d", time.Now().UnixNano())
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

func TestSummaryCollectorStopsWithRelationalBackends(t *testing.T) {
	for _, backend := range []string{"sqlite", "postgres"} {
		t.Run(backend, func(t *testing.T) {
			store := openRelationalBackend(t, backend)
			ctx := context.Background()
			now := time.Now().UTC()
			// Crosses a month boundary for SQLite's monthly event files.
			stoppedAt := now.Add(-20 * 24 * time.Hour).Truncate(time.Millisecond)
			for _, e := range []schema.Event{
				collectorDisabledEvent("01JQSTOPCPU0000000000000001", "cpu", "runtime", stoppedAt),
				collectorDisabledEvent("01JQSTOPDSK0000000000000001", "diskio", "runtime", stoppedAt.Add(time.Second)),
				// An older stop for cpu, superseded by a restart, must not win.
				collectorDisabledEvent("01JQSTOPCPU0000000000000000", "cpu", "runtime", stoppedAt.Add(-5*24*time.Hour)),
				collectorDisabledEvent("01JQSTARTUP000000000000000", "smart", "startup", stoppedAt.Add(-4*24*time.Hour)),
				// Unrelated events of other types are ignored.
				{ID: "01JQOTHER00000000000000000", TS: stoppedAt.Add(time.Hour), HostID: stopsHost, Source: "kernel", Type: "kernel.oom", Severity: schema.SeverityError, Title: "oom", Schema: schema.CurrentSchemaVersion},
			} {
				if err := store.InsertEvent(ctx, e); err != nil {
					t.Fatalf("insert %s: %v", e.ID, err)
				}
			}
			metrics := &fakeMetrics{samples: map[string][]metricstore.Sample{
				"bitacora_cpu_usage_ratio":       {cpuSample(stoppedAt.Add(-10 * time.Second))},
				"bitacora_disk_read_bytes_total": {diskSample(stoppedAt.Add(-10 * time.Second))},
			}}

			got := stopsByCollector(summaryStops(t, &Server{Metrics: metrics, Events: store}))
			if len(got) != 2 {
				t.Fatalf("stops = %+v, want cpu and diskio", got)
			}
			if cpu := got["cpu"]; !cpu.Since.Equal(stoppedAt) {
				t.Errorf("cpu since = %s, want %s (the newest stop)", cpu.Since, stoppedAt)
			}
			if _, ok := got["diskio"]; !ok {
				t.Errorf("diskio missing: %+v", got)
			}
			start := schema.Event{ID: "01JQSTARTAGENT000000000001", TS: stoppedAt.Add(2 * time.Hour), HostID: stopsHost, Source: "agent", Type: "agent.started", Severity: schema.SeverityInfo, Title: "started", Schema: schema.CurrentSchemaVersion}
			// A successful retry of diskio clears its stop on its own.
			if err := store.InsertEvent(ctx, collectorRecoveredEvent("01JQBACKDSK0000000000000001", "diskio", stoppedAt.Add(5*time.Minute))); err != nil {
				t.Fatal(err)
			}
			got = stopsByCollector(summaryStops(t, &Server{Metrics: metrics, Events: store}))
			if _, ok := got["diskio"]; ok || len(got) != 1 {
				t.Fatalf("stops after diskio recovered = %+v, want only cpu", got)
			}
			if got := summaryStops(t, &Server{Metrics: metrics, Events: store}); len(got) != 1 {
				t.Fatalf("stops = %+v", got)
			}
			if err := store.InsertEvent(ctx, start); err != nil {
				t.Fatal(err)
			}
			if got := summaryStops(t, &Server{Metrics: metrics, Events: store}); len(got) != 0 {
				t.Fatalf("stops after restart = %+v", got)
			}
		})
	}
}

type countingEventLister struct {
	*fakeEvents
	calls int
}

func (f *countingEventLister) ListEventPage(ctx context.Context, from, to time.Time, hostID, severity, eventType string, limit, offset int) ([]schema.Event, int, error) {
	f.calls++
	return f.fakeEvents.ListEventPage(ctx, from, to, hostID, severity, eventType, limit, offset)
}

func TestCollectorStopsCacheRefreshesAndUsesCurrentSamples(t *testing.T) {
	now := time.Now().UTC()
	events := &countingEventLister{fakeEvents: &fakeEvents{events: []schema.Event{collectorDisabledEvent("stop", "cpu", "runtime", now.Add(-time.Minute))}}}
	srv := &Server{Events: events}
	stops, err := srv.cachedCollectorStops(context.Background(), stopsHost, now, nil)
	// Three queries: disables, the latest start, and recoveries since the
	// oldest candidate stop.
	if err != nil || len(stops) != 1 || events.calls != 3 {
		t.Fatalf("initial: stops=%v calls=%d err=%v", stops, events.calls, err)
	}
	stops, err = srv.cachedCollectorStops(context.Background(), stopsHost, now.Add(time.Second), map[string]time.Time{"cpu": now})
	if err != nil || len(stops) != 0 || events.calls != 3 {
		t.Fatalf("cached: stops=%v calls=%d err=%v", stops, events.calls, err)
	}
	_, err = srv.cachedCollectorStops(context.Background(), stopsHost, now.Add(11*time.Second), nil)
	if err != nil || events.calls != 6 {
		t.Fatalf("refresh: calls=%d err=%v", events.calls, err)
	}
}

// blockingEventLister holds every ListEventPage call for one host until
// release is closed, the way a slow database query would.
type blockingEventLister struct {
	*fakeEvents
	slowHost string
	entered  chan struct{}
	release  chan struct{}
	once     sync.Once
}

func (f *blockingEventLister) ListEventPage(ctx context.Context, from, to time.Time, hostID, severity, eventType string, limit, offset int) ([]schema.Event, int, error) {
	if hostID == f.slowHost {
		f.once.Do(func() { close(f.entered) })
		<-f.release
	}
	return f.fakeEvents.ListEventPage(ctx, from, to, hostID, severity, eventType, limit, offset)
}

// A slow refresh for one host must not hold the cache lock: /v1/summary for
// every other host would queue behind that one database query.
func TestCollectorStopsSlowRefreshDoesNotBlockOtherHosts(t *testing.T) {
	now := time.Now().UTC()
	events := &blockingEventLister{
		fakeEvents: &fakeEvents{events: []schema.Event{collectorDisabledEvent("stop", "cpu", "runtime", now.Add(-time.Minute))}},
		slowHost:   "host-slate-07",
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	srv := &Server{Events: events}

	slowDone := make(chan error, 1)
	go func() {
		_, err := srv.cachedCollectorStops(context.Background(), "host-slate-07", now, nil)
		slowDone <- err
	}()
	<-events.entered

	fastDone := make(chan []CollectorStop, 1)
	go func() {
		stops, err := srv.cachedCollectorStops(context.Background(), stopsHost, now, nil)
		if err != nil {
			t.Error(err)
		}
		fastDone <- stops
	}()
	select {
	case stops := <-fastDone:
		if len(stops) != 1 || stops[0].Collector != "cpu" {
			t.Fatalf("other host's stops = %+v, want the cpu stop", stops)
		}
	case <-time.After(2 * time.Second):
		close(events.release)
		t.Fatal("another host's summary waited for a slow refresh of a different host")
	}

	close(events.release)
	if err := <-slowDone; err != nil {
		t.Fatal(err)
	}
}

// While one request refreshes a host whose entry has expired, other
// requests for that host get the previous answer instead of waiting or
// issuing the same queries again.
func TestCollectorStopsServesPreviousEntryDuringRefresh(t *testing.T) {
	now := time.Now().UTC()
	events := &blockingEventLister{
		fakeEvents: &fakeEvents{events: []schema.Event{collectorDisabledEvent("stop", "cpu", "runtime", now.Add(-time.Minute))}},
		slowHost:   "",
		entered:    make(chan struct{}),
		release:    make(chan struct{}),
	}
	srv := &Server{Events: events}
	if _, err := srv.cachedCollectorStops(context.Background(), stopsHost, now, nil); err != nil {
		t.Fatal(err)
	}

	events.slowHost = stopsHost
	later := now.Add(11 * time.Second)
	refreshDone := make(chan error, 1)
	go func() {
		_, err := srv.cachedCollectorStops(context.Background(), stopsHost, later, nil)
		refreshDone <- err
	}()
	<-events.entered

	staleDone := make(chan []CollectorStop, 1)
	go func() {
		stops, _ := srv.cachedCollectorStops(context.Background(), stopsHost, later, nil)
		staleDone <- stops
	}()
	select {
	case stops := <-staleDone:
		if len(stops) != 1 {
			t.Fatalf("stops during refresh = %+v, want the previous entry", stops)
		}
	case <-time.After(2 * time.Second):
		close(events.release)
		t.Fatal("a request for the same host waited for an in-flight refresh despite a previous entry")
	}
	close(events.release)
	if err := <-refreshDone; err != nil {
		t.Fatal(err)
	}
}
