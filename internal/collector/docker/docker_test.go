package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

const (
	containerA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	containerB = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

type recordingSink struct {
	counters    []call
	gauges      []call
	inventories []collector.Inventory
	events      []collector.Event
}

type call struct {
	name   string
	value  float64
	labels collector.Labels
}

func (s *recordingSink) Gauge(name string, value float64, labels collector.Labels) {
	s.gauges = append(s.gauges, call{name, value, labels})
}
func (s *recordingSink) Counter(name string, value float64, labels collector.Labels) {
	s.counters = append(s.counters, call{name, value, labels})
}
func (s *recordingSink) Event(e collector.Event)              { s.events = append(s.events, e) }
func (s *recordingSink) LogLines(string, []collector.LogLine) {}
func (s *recordingSink) Inventory(inv collector.Inventory) {
	s.inventories = append(s.inventories, inv)
}

func TestCollector_ReadsCPUAndMemoryFromCgroupFixtures(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"cgroup_root": "testdata/cgroup"}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if len(sink.counters) != 2 {
		t.Fatalf("expected 2 cpu counter samples (one per container), got %d", len(sink.counters))
	}
	if len(sink.gauges) != 2 {
		t.Fatalf("expected 2 memory gauge samples, got %d", len(sink.gauges))
	}

	foundA := false
	for _, c := range sink.counters {
		if c.labels["container_id"] == containerA[:12] {
			foundA = true
			// usage_usec 12345678 -> seconds
			want := 12345678.0 / 1e6
			if diff := c.value - want; diff > 1e-9 || diff < -1e-9 {
				t.Fatalf("expected cpu seconds %.6f for container A, got %.6f", want, c.value)
			}
		}
	}
	if !foundA {
		t.Fatal("expected a cpu sample for container A")
	}

	for _, g := range sink.gauges {
		if g.labels["container_id"] == containerA[:12] && g.value != 104857600 {
			t.Fatalf("expected memory.current 104857600 for container A, got %v", g.value)
		}
	}
}

func TestCollector_WithoutMetadataFallsBackToTruncatedIDAsName(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"cgroup_root": "testdata/cgroup"}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	for _, g := range sink.gauges {
		if g.labels["container_name"] != g.labels["container_id"] {
			t.Fatalf("expected container_name to fall back to the truncated id without a metadata client, got %+v", g.labels)
		}
	}
}

func TestCollector_WithMetadataUsesRealContainerNames(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/containers/json" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]containerListEntry{
			{ID: containerA, Names: []string{"/web"}, State: "running"},
			{ID: containerB, Names: []string{"/db"}, State: "running"},
		})
	}))
	defer server.Close()

	c := New()
	if err := c.Init(context.Background(), collector.Config{
		"cgroup_root":             "testdata/cgroup",
		"docker_socket_proxy_url": server.URL,
	}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	gotNames := map[string]string{}
	for _, g := range sink.gauges {
		gotNames[g.labels["container_id"]] = g.labels["container_name"]
	}
	if gotNames[containerA[:12]] != "web" {
		t.Fatalf("expected container A named 'web', got %+v", gotNames)
	}
	if gotNames[containerB[:12]] != "db" {
		t.Fatalf("expected container B named 'db', got %+v", gotNames)
	}
}

func TestCollector_MetadataProxyDownKeepsResourceMetricsAndReturnsNil(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{
		"cgroup_root":             "testdata/cgroup",
		"docker_socket_proxy_url": "http://127.0.0.1:1", // nothing listens here
	}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("an unreachable optional proxy must not fail the collector: %v", err)
	}
	if len(sink.gauges) != 2 {
		t.Fatalf("expected resource metrics to still be emitted in degraded mode, got %d gauges", len(sink.gauges))
	}
}

func TestCollector_NoContainersIsNotAnError(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"cgroup_root": "testdata/empty-cgroup"}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("expected a missing/empty cgroup root not to error, got %v", err)
	}
}

func TestCollector_RespectsContextCancellation(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"cgroup_root": "testdata/cgroup"}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := c.Collect(ctx, &recordingSink{}); err == nil {
		t.Fatal("expected Collect to return an error for an already-cancelled context")
	}
}

// containerStopped has no cgroup scope under testdata/cgroup on purpose:
// Docker removes a stopped container's scope, which is exactly why a
// stopped container used to vanish from the panel. It can only be known
// through the metadata list.
const containerStopped = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

// dockerAPI replays the read-only list and inspect responses the collector
// needs. It fails any mutation or unexpected endpoint, preserving ADR-0012.
func dockerAPI(t *testing.T, entries []containerListEntry) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("the proxy must only ever be read from, got %s %s", r.Method, r.URL)
			http.Error(w, "read-only", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Path == "/containers/json" {
			if r.URL.Query().Get("all") != "true" {
				t.Errorf("the container list must be requested with all=true, or stopped containers are invisible; got %q", r.URL.RawQuery)
			}
			_ = json.NewEncoder(w).Encode(entries)
			return
		}
		for _, entry := range entries {
			if r.URL.Path == "/containers/"+entry.ID+"/json" {
				_, _ = w.Write([]byte(`{"State":{"StartedAt":"2025-11-24T16:30:00Z"}}`))
				return
			}
		}
		if strings.HasPrefix(r.URL.Path, "/containers/") {
			t.Errorf("unexpected container inspection endpoint %q", r.URL.Path)
		} else {
			t.Errorf("unexpected proxy endpoint %q", r.URL.Path)
		}
		http.NotFound(w, r)
	}))
}

func collectWith(t *testing.T, server *httptest.Server) *recordingSink {
	t.Helper()
	c := New()
	cfg := collector.Config{"cgroup_root": "testdata/cgroup"}
	if server != nil {
		cfg["docker_socket_proxy_url"] = server.URL
	}
	if err := c.Init(context.Background(), cfg, &collector.HostInfo{ID: "host-1"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	return sink
}

func soleInventory(t *testing.T, sink *recordingSink) collector.Inventory {
	t.Helper()
	if len(sink.inventories) != 1 {
		t.Fatalf("expected exactly one container inventory snapshot, got %d", len(sink.inventories))
	}
	inv := sink.inventories[0]
	if inv.Kind != schema.InventoryDockerContainer {
		t.Fatalf("unexpected inventory kind %q", inv.Kind)
	}
	if inv.HostID != "host-1" {
		t.Fatalf("expected the snapshot stamped with the host id, got %q", inv.HostID)
	}
	if inv.ReportedAt.IsZero() {
		t.Fatal("expected reported_at to be set")
	}
	if err := inv.Validate(); err != nil {
		t.Fatalf("the emitted snapshot must be valid: %v", err)
	}
	return inv
}

func itemByName(t *testing.T, inv collector.Inventory, name string) schema.InventoryItem {
	t.Helper()
	for _, item := range inv.Items {
		if item.Name == name {
			return item
		}
	}
	t.Fatalf("no inventory item named %q in %+v", name, inv.Items)
	return schema.InventoryItem{}
}

// The four states the panel has to tell apart, from one recorded response.
func TestCollector_ReportsEveryContainerStateFromTheMetadataList(t *testing.T) {
	server := dockerAPI(t, []containerListEntry{
		{ID: containerA, Names: []string{"/web"}, State: "running", Status: "Up 3 hours (healthy)", Image: "nginx:1.25"},
		{ID: containerB, Names: []string{"/db"}, State: "paused", Status: "Up 2 days (Paused)", Image: "postgres:16"},
		{ID: containerStopped, Names: []string{"/backup"}, State: "exited", Status: "Exited (0) 2 days ago", Image: "restic:0.17"},
	})
	defer server.Close()

	inv := soleInventory(t, collectWith(t, server))

	if len(inv.Items) != 3 {
		t.Fatalf("expected all three containers listed, got %d: %+v", len(inv.Items), inv.Items)
	}

	web := itemByName(t, inv, "web")
	if web.Attrs["state"] != "running" {
		t.Fatalf("expected web running, got %+v", web.Attrs)
	}
	if web.Attrs["health"] != "healthy" {
		t.Fatalf("expected web healthy, got %+v", web.Attrs)
	}
	if web.Attrs["image"] != "nginx:1.25" {
		t.Fatalf("expected web's image reported, got %+v", web.Attrs)
	}
	if web.ID != containerA[:12] {
		t.Fatalf("expected the 12-char id ADR-0006 asks for, got %q", web.ID)
	}
	if web.Attrs["started_at"] != "2025-11-24T16:30:00Z" {
		t.Fatalf("expected Docker's actual start instant in UTC RFC3339, got %q", web.Attrs["started_at"])
	}

	db := itemByName(t, inv, "db")
	if db.Attrs["state"] != "paused" {
		t.Fatalf("expected db paused, got %+v", db.Attrs)
	}
	// "Up 2 days (Paused)" has a parenthesis but no health verdict in it.
	if _, ok := db.Attrs["health"]; ok {
		t.Fatalf("a paused container with no healthcheck must report no health, got %+v", db.Attrs)
	}

	// The whole point of the change: a container with no cgroup scope left
	// is still listed, and it is listed as stopped rather than missing.
	backup := itemByName(t, inv, "backup")
	if backup.Attrs["state"] != "exited" {
		t.Fatalf("expected the stopped container reported as exited, got %+v", backup.Attrs)
	}
	if backup.Attrs["status"] != "Exited (0) 2 days ago" {
		t.Fatalf("expected Docker's own status line carried through, got %+v", backup.Attrs)
	}
}

func TestCollector_ReportsUnhealthyAsItsOwnAnswer(t *testing.T) {
	server := dockerAPI(t, []containerListEntry{
		{ID: containerA, Names: []string{"/web"}, State: "running", Status: "Up 10 minutes (unhealthy)"},
		{ID: containerB, Names: []string{"/db"}, State: "running", Status: "Up 5 seconds (health: starting)"},
	})
	defer server.Close()

	inv := soleInventory(t, collectWith(t, server))

	if got := itemByName(t, inv, "web").Attrs["health"]; got != "unhealthy" {
		t.Fatalf("expected web unhealthy, got %q", got)
	}
	// Starting is not yet a verdict, and must not be reported as either
	// healthy or unhealthy.
	if got := itemByName(t, inv, "db").Attrs["health"]; got != "starting" {
		t.Fatalf("expected db's healthcheck still starting, got %q", got)
	}
}

// An image without a healthcheck must report no health at all. Defaulting
// it to "healthy" would be the panel inventing a reassurance.
func TestCollector_ImageWithoutHealthcheckReportsNoHealth(t *testing.T) {
	server := dockerAPI(t, []containerListEntry{
		{ID: containerA, Names: []string{"/web"}, State: "running", Status: "Up 3 hours"},
	})
	defer server.Close()

	web := itemByName(t, soleInventory(t, collectWith(t, server)), "web")
	if got, ok := web.Attrs["health"]; ok {
		t.Fatalf("expected no health attr for an image that defines no healthcheck, got %q", got)
	}
}

// With no proxy configured the collector claims nothing: no snapshot at
// all, so the hub has none and the panel says it was never told. Resource
// metrics keep flowing (ADR-0005's degraded mode).
func TestCollector_WithoutProxyAssertsNoContainerState(t *testing.T) {
	sink := collectWith(t, nil)

	if len(sink.inventories) != 0 {
		t.Fatalf("expected no container inventory without a proxy, got %+v", sink.inventories)
	}
	if len(sink.gauges) != 2 {
		t.Fatalf("expected resource metrics to keep flowing, got %d gauges", len(sink.gauges))
	}
}

// A proxy that is configured but unreachable is the subtle case: an
// Inventory replaces the stored snapshot in full, so publishing an empty
// one would wipe every known state for a cycle on a single failed request.
// The collector publishes nothing, so the last good
// snapshot (with its own reported_at) stays; resource metrics still flow.
// Collect returns nil: the proxy is an optional enrichment, and an error
// would back the whole collector (cgroup metrics included) off.
func TestCollector_UnreachableProxyPublishesNoSnapshotAndKeepsMetrics(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{
		"cgroup_root":             "testdata/cgroup",
		"docker_socket_proxy_url": "http://127.0.0.1:1", // nothing listens here
	}, &collector.HostInfo{ID: "host-1"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("an unreachable optional proxy must not fail the collector: %v", err)
	}

	if len(sink.inventories) != 0 {
		t.Fatalf("an unreachable proxy must not replace the stored snapshot, got %+v", sink.inventories)
	}
	if len(sink.gauges) != 2 {
		t.Fatalf("expected resource metrics to keep flowing in degraded mode, got %d gauges", len(sink.gauges))
	}
}

func TestCollector_BoundsAgentSuppliedStrings(t *testing.T) {
	long := strings.Repeat("x", 5000)
	server := dockerAPI(t, []containerListEntry{
		{ID: containerA, Names: []string{"/" + long}, State: "running", Status: long, Image: long},
	})

	inv := soleInventory(t, collectWith(t, server))
	item := inv.Items[0]
	if n := len([]rune(item.Name)); n != maxNameLen {
		t.Fatalf("name not bounded: %d", n)
	}
	if n := len([]rune(item.Attrs["image"])); n != maxImageLen {
		t.Fatalf("image not bounded: %d", n)
	}
	if n := len([]rune(item.Attrs["status"])); n != maxStatusLen {
		t.Fatalf("status not bounded: %d", n)
	}
}

func TestTruncateNeverSplitsARune(t *testing.T) {
	got := truncate("ñññññ", 3)
	if got != "ñññ" {
		t.Fatalf("got %q", got)
	}
}

// A container the proxy names but the kernel has no scope for must not
// acquire invented resource readings: the inventory lists it, the metrics
// do not.
func TestCollector_StoppedContainerGetsNoResourceSamples(t *testing.T) {
	server := dockerAPI(t, []containerListEntry{
		{ID: containerA, Names: []string{"/web"}, State: "running", Status: "Up 3 hours"},
		{ID: containerStopped, Names: []string{"/backup"}, State: "exited", Status: "Exited (0) 2 days ago"},
	})
	defer server.Close()

	sink := collectWith(t, server)

	for _, g := range sink.gauges {
		if g.labels["container_id"] == containerStopped[:12] {
			t.Fatalf("a stopped container has no cgroup scope and must get no memory sample, got %+v", g)
		}
	}
	for _, c := range sink.counters {
		if c.labels["container_id"] == containerStopped[:12] {
			t.Fatalf("a stopped container must get no cpu sample, got %+v", c)
		}
	}
	itemByName(t, soleInventory(t, sink), "backup")
}

// An unnamed container still has to be identifiable, and schema
// validation requires a non-empty item id.
func TestCollector_UnnamedContainerFallsBackToItsShortID(t *testing.T) {
	server := dockerAPI(t, []containerListEntry{
		{ID: containerA, Names: nil, State: "running"},
	})
	defer server.Close()

	inv := soleInventory(t, collectWith(t, server))
	if len(inv.Items) != 1 {
		t.Fatalf("expected the unnamed container still listed, got %+v", inv.Items)
	}
	if inv.Items[0].Name != containerA[:12] {
		t.Fatalf("expected the short id as the fallback name, got %q", inv.Items[0].Name)
	}
}

// The failure is made visible once per transition, not once per cycle.
func TestCollector_ProxyFailureIsReportedOnTransitionsOnly(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{
		"cgroup_root":             "testdata/cgroup",
		"docker_socket_proxy_url": "http://127.0.0.1:1",
	}, &collector.HostInfo{ID: "host-1"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	sink := &recordingSink{}
	for range 3 {
		if err := c.Collect(context.Background(), sink); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if len(sink.events) != 1 || sink.events[0].Severity != schema.SeverityWarn {
		t.Fatalf("expected exactly one warning for three failing cycles, got %+v", sink.events)
	}
	if err := sink.events[0].Validate(); err != nil {
		t.Fatalf("the event must be valid: %v", err)
	}

	server := dockerAPI(t, []containerListEntry{{ID: containerA, Names: []string{"/web"}, State: "running"}})
	c.metadata = NewMetadataClient(server.URL)
	for range 2 {
		if err := c.Collect(context.Background(), sink); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if len(sink.events) != 2 || sink.events[1].Severity != schema.SeverityInfo {
		t.Fatalf("expected one recovery event, got %+v", sink.events)
	}
}
