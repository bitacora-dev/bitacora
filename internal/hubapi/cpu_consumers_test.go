package hubapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
)

type fakeCapabilities map[string]string

func (f fakeCapabilities) GetHostCapabilities(_ context.Context, hostID string) ([]byte, bool, error) {
	raw, ok := f[hostID]
	return []byte(raw), ok, nil
}

const cpuHost = "01J8X0000000000000000000"

// cpuSnapshot builds a stored cpu_consumers snapshot ending at end, with
// ten rows of 0.500, 0.400 ... cores, the first a container and the
// fourth a user slice.
func cpuSnapshot(end time.Time) schema.Inventory {
	items := []schema.InventoryItem{}
	ids := []string{
		"system.slice/docker-3f4e5d6c7b8a99887766554433221100ffeeddccbbaa00998877665544332211.scope",
		"system.slice/actions.runner.acme-widgets.runner-01.service",
		"system.slice",
		"user.slice/user-1001.slice",
		"init.scope", "system.slice/cron.service", "system.slice/ssh.service",
		"machine.slice/machine-qemu\\x2d1\\x2dlab\\x2dguest.scope",
		"system.slice/system-getty.slice/getty@tty1.service", "user.slice",
	}
	for i, id := range ids {
		cores := 1000 - 100*i // thousandths
		attrs := schema.Labels{
			"kind": "systemd_unit", "cores": fmt.Sprintf("%d.%03d", cores/1000, cores%1000),
			"user_cores": fmt.Sprintf("%d.%03d", cores/1000, cores%1000), "system_cores": "0.000",
		}
		switch i {
		case 0:
			attrs["kind"], attrs["container_id"] = "container", "3f4e5d6c7b8a"
		case 2:
			attrs["kind"], attrs["residual"] = "systemd_slice", "true"
		case 3:
			attrs["kind"], attrs["uid"], attrs["user_name"] = "user_slice", "1001", "ci-builder"
		}
		items = append(items, schema.InventoryItem{ID: id, Name: id, Attrs: attrs})
	}
	// Σ items = 5.500; other 0.250; unattributed 0.250; busy 6.000.
	return schema.Inventory{
		HostID: cpuHost, Kind: schema.InventoryCPUConsumers, ReportedAt: end, Schema: 1,
		Attrs: schema.Labels{
			"window_start": end.Add(-30 * time.Second).UTC().Format(time.RFC3339Nano),
			"window_end":   end.UTC().Format(time.RFC3339Nano),
			"online_cpus":  "8", "host_busy_cores": "6.000", "listed_cores": "5.500",
			"other_cores": "0.250", "unattributed_cores": "0.250", "source": "cgroup2",
			"coverage": "partial", "coverage_reason": "inconsistent_window",
		},
		Items: items,
	}
}

func dockerInventory() schema.Inventory {
	return schema.Inventory{
		HostID: cpuHost, Kind: schema.InventoryDockerContainer, ReportedAt: time.Now(), Schema: 1,
		Items: []schema.InventoryItem{{ID: "3f4e5d6c7b8a", Name: "build-cache-proxy", Attrs: schema.Labels{"state": "running"}}},
	}
}

func summaryCPUConsumers(t *testing.T, srv *Server) (map[string]json.RawMessage, CPUConsumersSummary) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/summary?host_id="+cpuHost, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("summary: %d %s", rec.Code, rec.Body.String())
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(rec.Body.Bytes(), &top); err != nil {
		t.Fatal(err)
	}
	raw, ok := top["cpu_consumers"]
	if !ok {
		t.Fatalf("summary has no cpu_consumers: %s", rec.Body.String())
	}
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	var got CPUConsumersSummary
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	return generic, got
}

func cpuServer(caps fakeCapabilities, invs ...schema.Inventory) *Server {
	byKey := map[string]schema.Inventory{}
	for _, inv := range invs {
		byKey[inv.HostID+"/"+string(inv.Kind)] = inv
	}
	srv := &Server{Metrics: &fakeMetrics{}, Events: &fakeEvents{}, Inventories: &fakeInventories{byHostKind: byKey}}
	if caps != nil {
		srv.Capabilities = caps
	}
	return srv
}

// ADR-0033 section 5: the panel tells four states apart, and never gets an
// invented zero. Each one is distinguishable from the API alone.
func TestSummaryCPUConsumersStates(t *testing.T) {
	fresh := cpuSnapshot(time.Now().Add(-20 * time.Second))
	old := cpuSnapshot(time.Now().Add(-5 * time.Minute))
	available := fakeCapabilities{cpuHost: `{"cpu.consumers":{"available":true,"detail":"cgroup2"},"init.systemd":{"available":true}}`}
	unavailable := fakeCapabilities{cpuHost: `{"cpu.consumers":{"available":false,"reason":"cgroup v2 unified hierarchy not mounted"}}`}
	olderAgent := fakeCapabilities{cpuHost: `{"container.cgroupv2":{"available":true}}`}

	cases := []struct {
		name   string
		srv    *Server
		state  string
		reason string
		top    int
	}{
		{"1: agent never declared the capability", cpuServer(olderAgent), "not_declared", "", 0},
		{"1: host never sent a manifest", cpuServer(fakeCapabilities{}), "not_declared", "", 0},
		{"2: declared unavailable", cpuServer(unavailable), "unavailable", "cgroup v2 unified hierarchy not mounted", 0},
		{"2: unavailable wins over an old snapshot", cpuServer(unavailable, old), "unavailable", "cgroup v2 unified hierarchy not mounted", 0},
		{"3: available, no snapshot yet", cpuServer(available), "no_data", "", 0},
		{"4: snapshot older than three intervals", cpuServer(available, old), "stale", "", 3},
		{"current snapshot", cpuServer(available, fresh), "current", "", 3},
		{"snapshot without a stored manifest", cpuServer(nil, fresh), "current", "", 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			generic, got := summaryCPUConsumers(t, tc.srv)
			if got.State != tc.state || got.Reason != tc.reason || len(got.Top) != tc.top {
				t.Fatalf("state=%q reason=%q top=%d, want %q %q %d", got.State, got.Reason, len(got.Top), tc.state, tc.reason, tc.top)
			}
			if got.IntervalSeconds != 30 {
				t.Fatalf("interval_seconds = %d", got.IntervalSeconds)
			}
			if string(generic["top"]) == "null" {
				t.Fatal("top must be an array, never null")
			}
			_, hasNumbers := generic["host_busy_cores"]
			if hasNumbers != (tc.top > 0) {
				t.Fatalf("numbers present = %v in state %s: a state without a snapshot must not carry figures", hasNumbers, got.State)
			}
		})
	}
}

// Amendment 2 to ADR-0015: at most 3 consumers in /v1/summary, the rest
// folded into other_cores so the identity still holds; container rows carry
// the name from the docker_container inventory.
func TestSummaryCPUConsumersExtract(t *testing.T) {
	end := time.Now().Add(-10 * time.Second).UTC().Truncate(time.Millisecond)
	srv := cpuServer(fakeCapabilities{cpuHost: `{"cpu.consumers":{"available":true,"detail":"cgroup2"}}`}, cpuSnapshot(end), dockerInventory())
	generic, got := summaryCPUConsumers(t, srv)

	if len(got.Top) != schema.CPUConsumersSummaryTopN {
		t.Fatalf("extract has %d consumers, want %d", len(got.Top), schema.CPUConsumersSummaryTopN)
	}
	if got.WindowEnd == nil || !got.WindowEnd.Equal(end) || got.WindowStart == nil || !got.WindowStart.Equal(end.Add(-30*time.Second)) {
		t.Fatalf("window = %v..%v", got.WindowStart, got.WindowEnd)
	}
	if *got.OnlineCPUs != 8 || *got.HostBusyCores != 6 || *got.UnattributedCores != 0.25 {
		t.Fatalf("header: %+v", got)
	}
	// other = 0.250 + rows 4..10 (0.7+0.6+0.5+0.4+0.3+0.2+0.1 = 2.8) = 3.050
	if *got.OtherCores != 3.05 {
		t.Fatalf("other_cores = %v, want 3.05", *got.OtherCores)
	}
	sum := 0.0
	for _, c := range got.Top {
		sum += c.Cores
	}
	if diff := sum + *got.OtherCores + *got.UnattributedCores - *got.HostBusyCores; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("extract identity broken by %v", diff)
	}
	if got.Coverage != "partial" || got.CoverageReason != "inconsistent_window" {
		t.Fatalf("coverage = %q/%q", got.Coverage, got.CoverageReason)
	}

	c := got.Top[0]
	if c.Kind != "container" || c.ContainerID != "3f4e5d6c7b8a" || c.ContainerName != "build-cache-proxy" || c.Cores != 1 {
		t.Fatalf("container row: %+v", c)
	}
	if got.Top[2].ID != "system.slice" || !got.Top[2].Residual || got.Top[2].Kind != "systemd_slice" {
		t.Fatalf("residual row: %+v", got.Top[2])
	}

	keys := make([]string, 0, len(generic))
	for k := range generic {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	want := "coverage,coverage_reason,host_busy_cores,interval_seconds,online_cpus,other_cores,reported_at,state,top,unattributed_cores,window_end,window_start"
	if strings.Join(keys, ",") != want {
		t.Fatalf("extract fields = %s\nwant           %s", strings.Join(keys, ","), want)
	}
}

func TestSummaryCPUConsumersUserSliceRow(t *testing.T) {
	inv := cpuSnapshot(time.Now())
	// The agent sends rows already ranked; put the user slice first.
	inv.Items[0], inv.Items[3] = inv.Items[3], inv.Items[0]
	srv := cpuServer(nil, inv)
	_, got := summaryCPUConsumers(t, srv)
	var user *CPUConsumer
	for i := range got.Top {
		if got.Top[i].Kind == "user_slice" {
			user = &got.Top[i]
		}
	}
	if user == nil || user.UID != "1001" || user.UserName != "ci-builder" {
		t.Fatalf("user slice row: %+v", got.Top)
	}
}

// The full list stays on GET /v1/inventory; container rows gain the name
// joined from the docker_container inventory.
func TestInventoryEndpointJoinsContainerNames(t *testing.T) {
	srv := cpuServer(nil, cpuSnapshot(time.Now()), dockerInventory())
	req := httptest.NewRequest(http.MethodGet, "/v1/inventory?host_id="+cpuHost+"&kind=cpu_consumers", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	var got schema.Inventory
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Items) != 10 || got.Attrs["window_end"] == "" {
		t.Fatalf("full snapshot not served: %+v", got)
	}
	if got.Items[0].Attrs["container_name"] != "build-cache-proxy" {
		t.Fatalf("container row not joined: %+v", got.Items[0])
	}
	for _, it := range got.Items[1:] {
		if _, ok := it.Attrs["container_name"]; ok {
			t.Fatalf("container_name on a non-container row: %+v", it)
		}
	}
}

func TestSummaryCPUConsumersSanitizesTheCapabilityReason(t *testing.T) {
	srv := cpuServer(fakeCapabilities{cpuHost: `{"cpu.consumers":{"available":false,"reason":"no\u001b[31m cgroup` + strings.Repeat("x", 400) + `"}}`})
	_, got := summaryCPUConsumers(t, srv)
	if strings.ContainsRune(got.Reason, 0x1b) || len(got.Reason) > 200 {
		t.Fatalf("reason not sanitized: %q", got.Reason)
	}
}

// The reason is stored as the agent sent it and served to the panel, so the
// read side drops the same invisible characters the manifest route refuses
// in a hostname: format characters (bidi overrides, zero-width), line and
// paragraph separators and private use.
func TestSummaryCPUConsumersDropsInvisibleCharactersFromTheReason(t *testing.T) {
	srv := cpuServer(fakeCapabilities{cpuHost: `{"cpu.consumers":{"available":false,"reason":"no\u202e cgroup\u200b v2\u2028 here\ue000"}}`})
	_, got := summaryCPUConsumers(t, srv)
	if got.Reason != "no cgroup v2 here" {
		t.Fatalf("reason = %q, want the invisible characters dropped", got.Reason)
	}
}

func TestMilliCoresRejectsNonFiniteAndExcessive(t *testing.T) {
	for _, raw := range []string{"NaN", "nan", "Inf", "+Inf", "-Inf", "1e300", "-1", "32768.001", ""} {
		t.Run(raw, func(t *testing.T) {
			if m, ok := milliCores(raw); ok {
				t.Fatalf("milliCores(%q) = %d, accepted", raw, m)
			}
		})
	}
	if m, ok := milliCores("3.500"); !ok || m != 3500 {
		t.Fatalf("milliCores(3.500) = %d, %t", m, ok)
	}
}

// A snapshot stored before ingest enforced the bounds never puts huge or
// negative figures in /v1/summary: the bad figure is left out.
func TestSummaryCPUConsumersDropsNonFiniteStoredFigures(t *testing.T) {
	inv := cpuSnapshot(time.Now())
	inv.Attrs["host_busy_cores"] = "1e300"
	inv.Attrs["unattributed_cores"] = "NaN"
	inv.Items[1].Attrs["cores"] = "Inf"
	raw, got := summaryCPUConsumers(t, cpuServer(nil, inv))
	if got.HostBusyCores != nil || got.UnattributedCores != nil {
		t.Fatalf("non-finite header figures served: busy=%v unattributed=%v", got.HostBusyCores, got.UnattributedCores)
	}
	if got.Top[1].Cores != 0 {
		t.Fatalf("non-finite row figure served: %v", got.Top[1].Cores)
	}
	for _, c := range got.Top {
		if c.Cores < 0 || c.Cores > schema.CPUConsumersMaxCores {
			t.Fatalf("out-of-range row in %s", raw)
		}
	}
}

// ADR-0033 review, MUST 1: a window ending after now plus the skew (a
// negative age) is never current; inside the skew it still is.
func TestSummaryCPUConsumersFutureSnapshotIsNotCurrent(t *testing.T) {
	for name, tc := range map[string]struct {
		ahead time.Duration
		want  string
	}{
		"a day ahead":       {24 * time.Hour, CPUConsumersStale},
		"just past skew":    {schema.MeasurementClockSkew + 5*time.Second, CPUConsumersStale},
		"inside the skew":   {schema.MeasurementClockSkew - 5*time.Second, CPUConsumersCurrent},
		"ordinary snapshot": {-10 * time.Second, CPUConsumersCurrent},
	} {
		t.Run(name, func(t *testing.T) {
			_, got := summaryCPUConsumers(t, cpuServer(nil, cpuSnapshot(time.Now().Add(tc.ahead))))
			if got.State != tc.want {
				t.Fatalf("state = %q, want %q", got.State, tc.want)
			}
		})
	}
}

type countingInventories struct {
	*fakeInventories
	dockerReads int
}

func (f *countingInventories) GetInventory(ctx context.Context, host string, kind schema.InventoryKind) (schema.Inventory, bool, error) {
	if kind == schema.InventoryDockerContainer {
		f.dockerReads++
	}
	return f.fakeInventories.GetInventory(ctx, host, kind)
}

// ADR-0033 review, SHOULD 5: the docker_container inventory is read only
// when a container made the top three.
func TestSummaryReadsDockerInventoryOnlyForTopContainers(t *testing.T) {
	for name, tc := range map[string]struct {
		drop  int
		reads int
	}{
		"no container in the top": {drop: 1, reads: 0},
		"container in the top":    {drop: 0, reads: 1},
	} {
		t.Run(name, func(t *testing.T) {
			inv := cpuSnapshot(time.Now())
			inv.Items = inv.Items[tc.drop:]
			srv := cpuServer(nil, inv, dockerInventory())
			counter := &countingInventories{fakeInventories: srv.Inventories.(*fakeInventories)}
			srv.Inventories = counter
			summaryCPUConsumers(t, srv)
			if counter.dockerReads != tc.reads {
				t.Fatalf("docker inventory read %d times, want %d", counter.dockerReads, tc.reads)
			}
		})
	}
}

// A stored snapshot eventually becomes stale when a backwards agent clock
// prevents newer windows from replacing it.
func TestSummaryBackwardsAgentClockEventuallyStale(t *testing.T) {
	stored := cpuSnapshot(time.Now().Add(-2 * time.Minute))
	db, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.UpsertInventory(context.Background(), stored); err != nil {
		t.Fatal(err)
	}
	older := cpuSnapshot(time.Now().Add(-time.Hour))
	if err := db.UpsertInventory(context.Background(), older); err != nil {
		t.Fatal(err)
	}
	srv := cpuServer(nil)
	srv.Inventories = db
	_, got := summaryCPUConsumers(t, srv)
	if got.State != CPUConsumersStale {
		t.Fatalf("state = %q, want stale", got.State)
	}
}
