package cpuconsumers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

const (
	cid1 = "3f4e5d6c7b8a99887766554433221100ffeeddccbbaa00998877665544332211"
	cid2 = "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90"
)

// --- fixtures and helpers --------------------------------------------------

// copyFixture copies testdata/<name> into a temporary root, so a test can
// move counters forward without touching the committed fixture.
func copyFixture(t *testing.T, name string) string {
	t.Helper()
	src := filepath.Join("testdata", name)
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, raw, 0o644)
	})
	if err != nil {
		t.Fatalf("copying fixture %s: %v", name, err)
	}
	return dst
}

func cgroupDir(root, rel string) string {
	return filepath.Join(root, "sys/fs/cgroup", rel)
}

type stat struct{ usage, user, system uint64 }

func readStat(t *testing.T, root, rel string) stat {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(cgroupDir(root, rel), "cpu.stat"))
	if err != nil {
		t.Fatalf("reading %s: %v", rel, err)
	}
	var s stat
	for _, line := range strings.Split(string(raw), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		v, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "usage_usec":
			s.usage = v
		case "user_usec":
			s.user = v
		case "system_usec":
			s.system = v
		}
	}
	return s
}

func writeStat(t *testing.T, root, rel string, s stat) {
	t.Helper()
	dir := cgroupDir(root, rel)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	content := fmt.Sprintf("usage_usec %d\nuser_usec %d\nsystem_usec %d\ncore_sched.force_idle_usec 0\nnr_periods 0\nnr_throttled 0\nthrottled_usec 0\nnr_bursts 0\nburst_usec 0\n", s.usage, s.user, s.system)
	if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// bump advances a cgroup's counters by usec, 90 % user and 10 % system.
func bump(t *testing.T, root, rel string, usec uint64) {
	t.Helper()
	s := readStat(t, root, rel)
	user := usec * 9 / 10
	writeStat(t, root, rel, stat{s.usage + usec, s.user + user, s.system + usec - user})
}

// setProcStat writes /proc/stat with the aggregate line advanced by busy
// and idle ticks (USER_HZ) since the fixture, and cpus per-CPU lines.
func setProcStat(t *testing.T, root string, busyTicks, idleTicks uint64, cpus int) {
	t.Helper()
	// Fixture aggregate: user 1000000 nice 2000 system 300000 idle 50000000
	// iowait 10000 irq 1000 softirq 2000 steal 500.
	var b strings.Builder
	fmt.Fprintf(&b, "cpu  %d 2000 300000 %d 10000 1000 2000 500 0 0\n", 1000000+busyTicks, 50000000+idleTicks)
	for i := 0; i < cpus; i++ {
		fmt.Fprintf(&b, "cpu%d 1 0 1 1 0 0 0 0 0 0\n", i)
	}
	b.WriteString("intr 1 0\nctxt 1\nbtime 1767088800\nprocesses 1\nprocs_running 1\nprocs_blocked 0\n")
	if err := os.WriteFile(filepath.Join(root, "proc/stat"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

type captureSink struct{ inventories []schema.Inventory }

func (s *captureSink) Gauge(string, float64, collector.Labels)   {}
func (s *captureSink) Counter(string, float64, collector.Labels) {}
func (s *captureSink) Event(collector.Event)                     {}
func (s *captureSink) LogLines(string, []collector.LogLine)      {}
func (s *captureSink) Inventory(inv collector.Inventory)         { s.inventories = append(s.inventories, inv) }

var t0 = time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)

func newTestCollector(t *testing.T, root string, clock *fakeClock) *Collector {
	t.Helper()
	c := New()
	c.now = clock.Now
	err := c.Init(context.Background(), collector.Config{
		"cpuconsumers_cgroup_root": filepath.Join(root, "sys/fs/cgroup"),
		"cpuconsumers_proc_stat":   filepath.Join(root, "proc/stat"),
		"cpuconsumers_passwd_file": filepath.Join(root, "etc/passwd"),
	}, &collector.HostInfo{ID: "01J8X0000000000000000000", Hostname: "lab-host"})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	return c
}

func collectOnce(t *testing.T, c *Collector) []schema.Inventory {
	t.Helper()
	sink := &captureSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return sink.inventories
}

func milli(t *testing.T, raw string) int64 {
	t.Helper()
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		t.Fatalf("not a number: %q", raw)
	}
	if f < 0 {
		t.Fatalf("negative value published: %q", raw)
	}
	return int64(f*1000 + 0.5)
}

// assertIdentity checks host_busy_cores = Σ items + other + unattributed
// (ADR-0033 section 4), exactly, in thousandths of a core.
func assertIdentity(t *testing.T, inv schema.Inventory) {
	t.Helper()
	var listed int64
	for _, it := range inv.Items {
		listed += milli(t, it.Attrs["cores"])
	}
	if got := milli(t, inv.Attrs["listed_cores"]); got != listed {
		t.Fatalf("listed_cores = %d, Σ items = %d", got, listed)
	}
	busy := milli(t, inv.Attrs["host_busy_cores"])
	other := milli(t, inv.Attrs["other_cores"])
	unattr := milli(t, inv.Attrs["unattributed_cores"])
	if busy != listed+other+unattr {
		t.Fatalf("identity broken: busy %d != listed %d + other %d + unattributed %d", busy, listed, other, unattr)
	}
}

func byID(inv schema.Inventory) map[string]schema.InventoryItem {
	out := map[string]schema.InventoryItem{}
	for _, it := range inv.Items {
		key := it.ID
		if it.Attrs["residual"] == "true" {
			key += " (residual)"
		}
		out[key] = it
	}
	return out
}

// steadyWindow moves the busy-runners fixture forward by one 30 s window
// with the deltas the TestSecondPass expectations are written against.
func steadyWindow(t *testing.T, root string) {
	t.Helper()
	for rel, usec := range map[string]uint64{
		"init.scope":   150_000,
		"system.slice": 90_000_000,
		"system.slice/actions.runner.acme-widgets.runner-01.service": 30_000_000,
		"system.slice/actions.runner.acme-widgets.runner-02.service": 24_000_000,
		"system.slice/actions.runner.acme-widgets.runner-03.service": 15_000_000,
		"system.slice/docker-" + cid1 + ".scope":                     3_000_000,
		"system.slice/cron.service":                                  300_000,
		"system.slice/build-cache.service":                           6_000_000,
		"system.slice/build-cache.service/worker":                    6_000_000,
		`system.slice/system-ci\x2dworker.slice`:                     9_000_000,
		`system.slice/system-ci\x2dworker.slice/ci-worker@1.service`: 4_500_000,
		`system.slice/system-ci\x2dworker.slice/ci-worker@2.service`: 3_000_000,
		"user.slice":                 6_300_000,
		"user.slice/user-1001.slice": 6_000_000,
		"user.slice/user-1001.slice/user@1001.service": 6_000_000,
		"machine.slice": 1_500_000,
		`machine.slice/machine-qemu\x2d1\x2dlab\x2dguest.scope`: 1_500_000,
	} {
		bump(t, root, rel, usec)
	}
	// 4 CPUs x 30 s x 100 Hz = 12000 ticks; 10500 busy = 3.5 cores.
	setProcStat(t, root, 10500, 1500, 4)
}

// --- tests -----------------------------------------------------------------

func TestContract(t *testing.T) {
	c := New()
	if c.Name() != "cpuconsumers" {
		t.Fatalf("Name = %q", c.Name())
	}
	if got := c.Requires(); len(got) != 1 || got[0] != capabilities.CPUConsumers {
		t.Fatalf("Requires = %v, want [cpu.consumers]", got)
	}
}

func TestFirstPassSetsBaselineAndPublishesNothing(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	if got := collectOnce(t, c); len(got) != 0 {
		t.Fatalf("first pass published %d snapshots, want none (no zeros invented)", len(got))
	}
}

func TestSecondPassAttributesTheBusyRunners(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)

	steadyWindow(t, root)
	clock.now = t0.Add(30 * time.Second)
	got := collectOnce(t, c)
	if len(got) != 1 {
		t.Fatalf("published %d snapshots, want 1", len(got))
	}
	inv := got[0]
	if err := inv.Validate(); err != nil {
		t.Fatalf("snapshot invalid: %v", err)
	}
	if inv.Kind != schema.InventoryCPUConsumers || inv.HostID != "01J8X0000000000000000000" || !inv.ReportedAt.Equal(clock.now) {
		t.Fatalf("snapshot identity: %+v", inv)
	}

	wantHeader := map[string]string{
		"window_start": "2026-12-30T10:00:00Z", "window_end": "2026-12-30T10:00:30Z",
		"online_cpus": "4", "host_busy_cores": "3.500", "listed_cores": "3.190",
		"other_cores": "0.075", "unattributed_cores": "0.235", "source": "cgroup2", "coverage": "full",
	}
	for k, v := range wantHeader {
		if inv.Attrs[k] != v {
			t.Errorf("header %s = %q, want %q", k, inv.Attrs[k], v)
		}
	}
	if _, ok := inv.Attrs["coverage_reason"]; ok {
		t.Errorf("full coverage must not carry a reason: %v", inv.Attrs)
	}

	wantOrder := []string{
		"system.slice/actions.runner.acme-widgets.runner-01.service",
		"system.slice/actions.runner.acme-widgets.runner-02.service",
		"system.slice/actions.runner.acme-widgets.runner-03.service",
		"system.slice/build-cache.service",
		"user.slice/user-1001.slice",
		`system.slice/system-ci\x2dworker.slice/ci-worker@1.service`,
		"system.slice/docker-" + cid1 + ".scope",
		`system.slice/system-ci\x2dworker.slice/ci-worker@2.service`,
		"system.slice",
		`machine.slice/machine-qemu\x2d1\x2dlab\x2dguest.scope`,
	}
	if len(inv.Items) != schema.CPUConsumersTopN {
		t.Fatalf("items = %d, want N = 10", len(inv.Items))
	}
	for i, id := range wantOrder {
		if inv.Items[i].ID != id || inv.Items[i].Name != id {
			t.Fatalf("item %d = %q/%q, want %q", i, inv.Items[i].ID, inv.Items[i].Name, id)
		}
	}

	items := byID(inv)
	runner := items["system.slice/actions.runner.acme-widgets.runner-01.service"]
	if runner.Attrs["kind"] != "systemd_unit" || runner.Attrs["cores"] != "1.000" || runner.Attrs["user_cores"] != "0.900" || runner.Attrs["system_cores"] != "0.100" {
		t.Errorf("runner row: %+v", runner.Attrs)
	}
	user := items["user.slice/user-1001.slice"]
	if user.Attrs["kind"] != "user_slice" || user.Attrs["uid"] != "1001" || user.Attrs["user_name"] != "ci-builder" || user.Attrs["cores"] != "0.200" {
		t.Errorf("user slice row: %+v", user.Attrs)
	}
	container := items["system.slice/docker-"+cid1+".scope"]
	if container.Attrs["kind"] != "container" || container.Attrs["container_id"] != cid1[:12] {
		t.Errorf("container row: %+v", container.Attrs)
	}
	residual := items["system.slice (residual)"]
	if residual.Attrs["kind"] != "systemd_slice" || residual.Attrs["residual"] != "true" || residual.Attrs["cores"] != "0.090" {
		t.Errorf("system.slice residual row: %+v", residual.Attrs)
	}
	vm := items[`machine.slice/machine-qemu\x2d1\x2dlab\x2dguest.scope`]
	if vm.Attrs["kind"] != "vm" || vm.Attrs["cores"] != "0.050" {
		t.Errorf("vm row: %+v", vm.Attrs)
	}
	for id, it := range items {
		if strings.HasSuffix(id, "(residual)") {
			continue
		}
		if _, ok := it.Attrs["residual"]; ok {
			t.Errorf("non-residual row %s carries residual", id)
		}
	}
	assertIdentity(t, inv)

	raw, _ := json.Marshal(inv)
	for _, forbidden := range []string{"Pat Example", "Room 42", "sneaky-name", "build-cache.service/worker", "lab-host"} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("snapshot leaks %q: %s", forbidden, raw)
		}
	}
}

// Instances of a template live one level deeper, in system-<t>.slice: the
// collector descends there (and only there) so each instance has its name.
func TestTemplateInstancesAreNamedAndOnlyThereIsDepthThree(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	// Push the template slice and its residual into the top-N.
	bump(t, root, "system.slice", 20_000_000)
	bump(t, root, `system.slice/system-ci\x2dworker.slice`, 20_000_000)
	bump(t, root, `system.slice/system-ci\x2dworker.slice/ci-worker@2.service`, 10_000_000)
	setProcStat(t, root, 12000, 0, 4)
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]
	items := byID(inv)
	if it, ok := items[`system.slice/system-ci\x2dworker.slice (residual)`]; !ok || it.Attrs["kind"] != "systemd_slice" {
		t.Fatalf("template slice residual row missing: %v", inv.Items)
	}
	if _, ok := items[`system.slice/system-ci\x2dworker.slice/ci-worker@2.service`]; !ok {
		t.Fatalf("template instance not named: %v", inv.Items)
	}
	for id := range items {
		if strings.Count(strings.TrimSuffix(id, " (residual)"), "/") > 2 {
			t.Fatalf("descended too deep: %s", id)
		}
		if strings.HasPrefix(id, "user.slice/user-1001.slice/") {
			t.Fatalf("descended below a user slice: %s", id)
		}
	}
	assertIdentity(t, inv)
}

// ADR-0033 section 4, rule 1: a parent whose children add up to more than
// the parent (non-atomic reads) gets a residual clamped to 0, nobody else
// is charged, and more than 1 % of online_cpus marks the snapshot partial.
func TestNegativeParentResidualIsClampedAndMarked(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	// Children of machine.slice add 1.5 s more than the slice itself:
	// 0.05 cores = 1.25 % of 4 CPUs.
	bump(t, root, `machine.slice/machine-qemu\x2d1\x2dlab\x2dguest.scope`, 1_500_000)
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]

	if inv.Attrs["coverage"] != "partial" || inv.Attrs["coverage_reason"] != "inconsistent_window" {
		t.Fatalf("coverage = %q/%q", inv.Attrs["coverage"], inv.Attrs["coverage_reason"])
	}
	if vm := byID(inv)[`machine.slice/machine-qemu\x2d1\x2dlab\x2dguest.scope`]; vm.Attrs["cores"] != "0.100" {
		t.Fatalf("the child keeps its own measure: %+v", vm.Attrs)
	}
	// machine.slice's residual (-0.05) is clamped to 0 and falls outside
	// the top 10: other_cores must not be reduced by it.
	if inv.Attrs["other_cores"] != "0.075" || inv.Attrs["unattributed_cores"] != "0.185" {
		t.Fatalf("the clamped residual was charged to someone: %v", inv.Attrs)
	}
	assertIdentity(t, inv)
}

// A small negative residual (under 1 %) is clamped silently.
func TestSmallNegativeParentResidualKeepsFullCoverage(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	bump(t, root, `machine.slice/machine-qemu\x2d1\x2dlab\x2dguest.scope`, 300_000) // 0.01 cores
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]
	if inv.Attrs["coverage"] != "full" {
		t.Fatalf("coverage = %q/%q", inv.Attrs["coverage"], inv.Attrs["coverage_reason"])
	}
	assertIdentity(t, inv)
}

// Rule 2: a child that vanished inside the window can no longer be read,
// but its consumption is in the parent's counter and lands in the parent's
// residual row instead of being lost.
func TestVanishedChildLandsInParentResidual(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	runner := "system.slice/actions.runner.acme-widgets.runner-01.service"
	if err := os.RemoveAll(cgroupDir(root, runner)); err != nil {
		t.Fatal(err)
	}
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]
	items := byID(inv)
	if _, ok := items[runner]; ok {
		t.Fatal("a vanished cgroup cannot be published")
	}
	if got := items["system.slice (residual)"].Attrs["cores"]; got != "1.090" {
		t.Fatalf("system.slice residual = %q, want 1.090 (0.09 + the vanished runner's 1.0)", got)
	}
	if inv.Attrs["coverage"] != "full" {
		t.Fatalf("a vanished child is not a coverage problem: %v", inv.Attrs)
	}
	assertIdentity(t, inv)
}

// Rule 3: a child seen for the first time has no baseline, is not
// published, and its consumption stays in the parent's residual; it shows
// up by name from the next window.
func TestNewChildWithoutBaselineWaitsOneWindow(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	fresh := "system.slice/run-r0a1b2c3.service"
	writeStat(t, root, fresh, stat{15_000_000, 13_500_000, 1_500_000})
	bump(t, root, "system.slice", 15_000_000)
	setProcStat(t, root, 12000, 0, 4)
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]
	items := byID(inv)
	if _, ok := items[fresh]; ok {
		t.Fatal("a cgroup without baseline was published")
	}
	if got := items["system.slice (residual)"].Attrs["cores"]; got != "0.590" {
		t.Fatalf("system.slice residual = %q, want 0.590", got)
	}
	assertIdentity(t, inv)

	bump(t, root, fresh, 15_000_000)
	bump(t, root, "system.slice", 15_000_000)
	setProcStat(t, root, 12000+6000, 6000, 4)
	clock.now = t0.Add(60 * time.Second)
	inv = collectOnce(t, c)[0]
	if it, ok := byID(inv)[fresh]; !ok || it.Attrs["cores"] != "0.500" {
		t.Fatalf("second window: %v", inv.Items)
	}
}

// Rule 4: a counter that goes backwards (cgroup recreated with the same
// name) restarts that cgroup's baseline: no negative delta, no row.
func TestCounterResetRestartsBaseline(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	runner := "system.slice/actions.runner.acme-widgets.runner-02.service"
	writeStat(t, root, runner, stat{2_000_000, 1_800_000, 200_000})
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]
	if _, ok := byID(inv)[runner]; ok {
		t.Fatal("a reset counter produced a row")
	}
	assertIdentity(t, inv)

	bump(t, root, runner, 3_000_000)
	bump(t, root, "system.slice", 3_000_000)
	setProcStat(t, root, 10500+3000, 1500+9000, 4)
	clock.now = t0.Add(60 * time.Second)
	inv = collectOnce(t, c)[0]
	if it := byID(inv)[runner]; it.Attrs["cores"] != "0.100" {
		t.Fatalf("after the reset window: %+v", it.Attrs)
	}
}

// Rule 5: when the cgroup rows add up to more than /proc/stat says the host
// was busy by over 2 % of online_cpus, unattributed is 0, not negative,
// and the snapshot is partial.
func TestGlobalNegativeUnattributedIsClampedAndMarked(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	setProcStat(t, root, 9000, 3000, 4) // 3.0 busy cores against 3.265 attributed
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]
	if inv.Attrs["unattributed_cores"] != "0.000" || inv.Attrs["coverage"] != "partial" || inv.Attrs["coverage_reason"] != "inconsistent_window" {
		t.Fatalf("header: %v", inv.Attrs)
	}
	if inv.Attrs["host_busy_cores"] != "3.000" {
		t.Fatalf("host total must stay the /proc/stat figure: %v", inv.Attrs)
	}
}

// ADR-0033 section 3: at most 512 cgroups read per cycle, depth 1 first,
// then children by name; what does not fit stays in its parent's residual
// and the snapshot says truncated. The state stays bounded too.
func TestCgroupCapTruncatesAndBoundsState(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	for i := 0; i < 600; i++ {
		writeStat(t, root, fmt.Sprintf("system.slice/job-%04d.service", i), stat{1_000_000, 900_000, 100_000})
	}
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	if got := len(c.prev.cgroups); got > maxCgroups {
		t.Fatalf("state holds %d cgroups, cap is %d", got, maxCgroups)
	}

	steadyWindow(t, root)
	for i := 0; i < 600; i++ {
		bump(t, root, fmt.Sprintf("system.slice/job-%04d.service", i), 30_000)
	}
	bump(t, root, "system.slice", 600*30_000)
	setProcStat(t, root, 11700, 300, 4)
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]
	if inv.Attrs["coverage"] != "truncated" || inv.Attrs["coverage_reason"] != "cgroup_limit" {
		t.Fatalf("coverage = %q/%q", inv.Attrs["coverage"], inv.Attrs["coverage_reason"])
	}
	if c.lastReads > maxCgroups {
		t.Fatalf("read %d cgroups, cap is %d", c.lastReads, maxCgroups)
	}
	if got := len(c.prev.cgroups); got > maxCgroups {
		t.Fatalf("state holds %d cgroups, cap is %d", got, maxCgroups)
	}
	items := byID(inv)
	// Depth 1 is read first, then children by name: system.slice's 600
	// jobs use up the budget before user.slice's child is reached, so the
	// user slice's consumption stays in user.slice's own residual.
	if _, ok := items["user.slice/user-1001.slice"]; ok {
		t.Fatalf("a cgroup past the cap was read: %v", inv.Items)
	}
	if it, ok := items["user.slice (residual)"]; !ok || it.Attrs["cores"] != "0.210" {
		t.Fatalf("user.slice residual: %+v (items %v)", it, inv.Items)
	}
	assertIdentity(t, inv)
}

func TestCancellationPublishesNothingAndKeepsBaseline(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)

	steadyWindow(t, root)
	clock.now = t0.Add(30 * time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sink := &captureSink{}
	if err := c.Collect(ctx, sink); !errors.Is(err, context.Canceled) {
		t.Fatalf("Collect on a cancelled context = %v, want context.Canceled", err)
	}
	if len(sink.inventories) != 0 {
		t.Fatal("a cancelled cycle published a snapshot")
	}
	if !c.prev.at.Equal(t0) {
		t.Fatalf("a cancelled cycle moved the baseline to %v", c.prev.at)
	}

	// The next full cycle measures against the original baseline.
	inv := collectOnce(t, c)[0]
	if inv.Attrs["window_start"] != "2026-12-30T10:00:00Z" {
		t.Fatalf("window_start = %q", inv.Attrs["window_start"])
	}
}

// A context cancelled in the middle of the walk is noticed between reads.
func TestCancellationMidWalk(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	ctx, cancel := context.WithCancel(context.Background())
	reads := 0
	c.beforeRead = func() {
		reads++
		if reads == 3 {
			cancel()
		}
	}
	if err := c.Collect(ctx, &captureSink{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	if c.prev != nil {
		t.Fatal("a cancelled first pass must not set a baseline")
	}
}

// The id is untrusted input (ADR-0005): control bytes and terminal escape
// sequences go, the systemd \xNN escape stays exactly as on disk, and the
// result is at most 255 bytes.
func TestSanitizeID(t *testing.T) {
	cases := map[string]string{
		`system.slice/system-ci\x2dworker.slice`:               `system.slice/system-ci\x2dworker.slice`,
		"system.slice/evil\x1b[31mred\x1b[0m.service":          "system.slice/evilred.service",
		"system.slice/osc\x1b]0;title\x07name.service":         "system.slice/oscname.service",
		"system.slice/bell\x07tab\tnl\nnul\x00del\x7f.service": "system.slice/belltabnlnuldel.service",
		"system.slice/c1\u009bcsi.service":                     "system.slice/c1csi.service",
		"system.slice/bad\xffutf8.service":                     "system.slice/badutf8.service",
	}
	for in, want := range cases {
		if got := sanitizeID(in); got != want {
			t.Errorf("sanitizeID(%q) = %q, want %q", in, got, want)
		}
	}
	long := "system.slice/" + strings.Repeat("é", 200) + ".service"
	got := sanitizeID(long)
	if len(got) > 255 || !strings.HasPrefix(got, "system.slice/é") || strings.ContainsRune(got, '\uFFFD') {
		t.Fatalf("long id: %d bytes, %q", len(got), got)
	}
}

func TestHostileUnitNameIsSanitizedInTheSnapshot(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	hostile := "system.slice/x\x1b[2Jwipe.service"
	writeStat(t, root, hostile, stat{1, 1, 0})
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	bump(t, root, hostile, 15_000_000)
	bump(t, root, "system.slice", 15_000_000)
	setProcStat(t, root, 12000, 0, 4)
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]
	if _, ok := byID(inv)["system.slice/xwipe.service"]; !ok {
		t.Fatalf("sanitized row missing: %v", inv.Items)
	}
	raw, _ := json.Marshal(inv)
	if strings.Contains(string(raw), `\u001b`) {
		t.Fatalf("escape byte left the host: %s", raw)
	}
}

// The closed field list (ADR-0033 section 2) enforced on what the collector
// actually emits, across every row kind: a new attribute fails this test.
func TestOnlyTheClosedFieldListLeavesTheHost(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]

	for k := range inv.Attrs {
		if !slices.Contains(schema.CPUConsumersHeaderAttrs, k) {
			t.Errorf("header attribute %q is not in ADR-0033's closed list", k)
		}
	}
	kinds := map[string]bool{}
	for _, it := range inv.Items {
		kinds[it.Attrs["kind"]] = true
		if it.Name != it.ID {
			t.Errorf("item name %q carries something other than the id %q", it.Name, it.ID)
		}
		for k := range it.Attrs {
			if !slices.Contains(schema.CPUConsumerItemAttrs, k) {
				t.Errorf("item %s: attribute %q is not in ADR-0033's closed list", it.ID, k)
			}
		}
		if it.Attrs["kind"] != "user_slice" {
			if _, ok := it.Attrs["user_name"]; ok {
				t.Errorf("user_name outside a user slice: %s", it.ID)
			}
			if _, ok := it.Attrs["uid"]; ok {
				t.Errorf("uid outside a user slice: %s", it.ID)
			}
		}
		if it.Attrs["kind"] != "container" {
			if _, ok := it.Attrs["container_id"]; ok {
				t.Errorf("container_id outside a container: %s", it.ID)
			}
		}
	}
	for _, k := range []string{"systemd_unit", "systemd_slice", "user_slice", "container", "vm"} {
		if !kinds[k] {
			t.Errorf("fixture did not exercise kind %q", k)
		}
	}

	raw, _ := json.Marshal(inv.Items)
	var generic []map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	for _, item := range generic {
		for k := range item {
			if k != "id" && k != "name" && k != "attrs" {
				t.Errorf("item field %q outside the inventory item shape", k)
			}
		}
	}
}

// A cgroupfs Docker host puts containers at docker/<id>: first version
// reports them as plain cgroups with the full id (ADR-0033 section 1).
func TestCgroupfsDockerIsAPlainCgroup(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	writeStat(t, root, "docker", stat{1, 1, 0})
	writeStat(t, root, "docker/"+cid2, stat{1, 1, 0})
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)
	steadyWindow(t, root)
	bump(t, root, "docker", 15_000_000)
	bump(t, root, "docker/"+cid2, 15_000_000)
	setProcStat(t, root, 12000, 0, 4)
	clock.now = t0.Add(30 * time.Second)
	inv := collectOnce(t, c)[0]
	it, ok := byID(inv)["docker/"+cid2]
	if !ok || it.Attrs["kind"] != "cgroup" {
		t.Fatalf("cgroupfs container row: %+v (items %v)", it, inv.Items)
	}
	if _, ok := it.Attrs["container_id"]; ok {
		t.Fatal("a cgroupfs container is not linked to the docker inventory in the first version")
	}
}

// cgroup v1 and hybrid hosts declare the capability unavailable with the
// reason; the collector refuses to start on them as a second line.
func TestV1AndHybridHostsAreUnavailable(t *testing.T) {
	for _, host := range []string{"cgroup-v1", "hybrid"} {
		t.Run(host, func(t *testing.T) {
			cfg := capabilities.DefaultConfig
			cfg.Root, _ = filepath.Abs(filepath.Join("testdata", host))
			got := capabilities.Detect(cfg, "01HOST", "lab-host", "test", t0).Capabilities[capabilities.CPUConsumers]
			if got.Available || got.Reason != "cgroup v2 unified hierarchy not mounted" {
				t.Fatalf("cpu.consumers = %+v", got)
			}
			c := New()
			err := c.Init(context.Background(), collector.Config{
				"cpuconsumers_cgroup_root": filepath.Join("testdata", host, "sys/fs/cgroup"),
				"cpuconsumers_proc_stat":   filepath.Join("testdata", host, "proc/stat"),
			}, &collector.HostInfo{ID: "01HOST"})
			if err == nil {
				t.Fatal("Init accepted a non-unified cgroup hierarchy")
			}
		})
	}
	cfg := capabilities.DefaultConfig
	cfg.Root, _ = filepath.Abs(filepath.Join("testdata", "busy-runners"))
	if got := capabilities.Detect(cfg, "01HOST", "lab-host", "test", t0).Capabilities[capabilities.CPUConsumers]; !got.Available || got.Detail != "cgroup2" {
		t.Fatalf("busy-runners fixture: cpu.consumers = %+v", got)
	}
}

// ADR-0012: the collector only reads files. scripts/ci/check-no-exec.sh
// enforces it in CI; this keeps the failure next to the code.
func TestDoesNotImportOSExec(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			if imp.Path.Value == `"os/exec"` || imp.Path.Value == `"syscall"` {
				t.Fatalf("%s imports %s", name, imp.Path.Value)
			}
		}
	}
}

// ADR-0033 review, point 7: two paths longer than 255 bytes that share
// their first 255 bytes stay two ids, each at most 255 bytes, valid UTF-8
// and stable across cycles; a path that fits is never touched.
func TestLongIDsRemainDistinct(t *testing.T) {
	prefix := "system.slice/" + strings.Repeat("é", 150)
	a, b := sanitizeID(prefix+"-alpha.service"), sanitizeID(prefix+"-beta.service")
	if a == b {
		t.Fatalf("long ids collide: %q", a)
	}
	for _, id := range []string{a, b} {
		if len(id) > maxIDBytes || !utf8.ValidString(id) || !strings.HasPrefix(id, "system.slice/é") {
			t.Fatalf("cut id: %d bytes, %q", len(id), id)
		}
	}
	if sanitizeID(prefix+"-alpha.service") != a {
		t.Fatal("cut id is not deterministic")
	}
	fits := "system.slice/" + strings.Repeat("a", maxIDBytes-len("system.slice/"))
	if got := sanitizeID(fits); got != fits {
		t.Fatalf("a %d-byte id was changed: %q", len(fits), got)
	}
	// Escape sequences are removed before measuring: a raw path over the
	// limit whose clean form fits is not cut.
	raw := fits[:200] + strings.Repeat("\x1b[0m", 20)
	if got := sanitizeID(raw); got != fits[:200] {
		t.Fatalf("clean id that fits was cut: %q", got)
	}
}

func TestReadIntoRejectsSymlink(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("no-follow reader is Linux-specific")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := readInto(link, make([]byte, 20)); err == nil {
		t.Fatal("readInto followed a symlink")
	}
	c := &Collector{}
	if _, err := c.listDirs(link, nil); err == nil {
		t.Fatal("listDirs followed a symlink")
	}
}

// ADR-0033 review, point 6: listing a directory keeps at most maxListed
// names, and they are the smallest ones in name order whatever order the
// directory returns them in.
func TestDirectoryListingIsBoundedAndInNameOrder(t *testing.T) {
	dir := t.TempDir()
	for i := 599; i >= 0; i-- {
		if err := os.Mkdir(filepath.Join(dir, fmt.Sprintf("unit-%04d.service", i)), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c := &Collector{}
	names, err := c.listDirs(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(names) != maxListed {
		t.Fatalf("listed %d names, want %d", len(names), maxListed)
	}
	for i, name := range names {
		if want := fmt.Sprintf("unit-%04d.service", i); name != want {
			t.Fatalf("names[%d] = %q, want %q", i, name, want)
		}
	}
}

func TestKeepName(t *testing.T) {
	var names []string
	for _, n := range []string{"d", "b", "f", "a", "e", "c", "b"} {
		names = keepName(names, []byte(n), 3)
	}
	if got := strings.Join(names, ","); got != "a,b,c" {
		t.Fatalf("kept %q, want a,b,c", got)
	}
	full := []string{"a", "b", "c"}
	if allocs := testing.AllocsPerRun(100, func() { keepName(full, []byte("z"), 3) }); allocs != 0 {
		t.Fatalf("skipping a name past the cap allocated %v times", allocs)
	}
}

// A window longer than schema.MeasurementMaxWindow (a suspend, or a run of
// failed cycles under backoff) is not published: the pass becomes the new
// baseline, and the next ordinary window is published as usual.
func TestLongWindowRestartsTheBaseline(t *testing.T) {
	root := copyFixture(t, "busy-runners")
	clock := &fakeClock{now: t0}
	c := newTestCollector(t, root, clock)
	collectOnce(t, c)

	steadyWindow(t, root)
	clock.now = t0.Add(schema.MeasurementMaxWindow + time.Second)
	if got := collectOnce(t, c); len(got) != 0 {
		t.Fatalf("a %s window was published", schema.MeasurementMaxWindow+time.Second)
	}

	steadyWindow(t, root)
	setProcStat(t, root, 2*10500, 2*1500, 4) // steadyWindow sets absolute ticks
	clock.now = clock.now.Add(30 * time.Second)
	got := collectOnce(t, c)
	if len(got) != 1 {
		t.Fatalf("published %d snapshots after the new baseline, want 1", len(got))
	}
	start, _ := time.Parse(time.RFC3339Nano, got[0].Attrs["window_start"])
	if want := t0.Add(schema.MeasurementMaxWindow + time.Second); !start.Equal(want) {
		t.Fatalf("window_start = %s, want the new baseline %s", start, want)
	}
	if err := got[0].ValidateForIngest(clock.now); err != nil {
		t.Fatalf("published snapshot fails the hub's checks: %v", err)
	}
}

func TestPublishableWindow(t *testing.T) {
	if !publishableWindow(t0, t0.Add(30*time.Second)) || !publishableWindow(t0, t0.Add(schema.MeasurementMaxWindow)) {
		t.Fatal("ordinary windows rejected")
	}
	for name, end := range map[string]time.Time{
		"zero": t0, "negative": t0.Add(-time.Second), "too long": t0.Add(schema.MeasurementMaxWindow + time.Millisecond),
	} {
		if publishableWindow(t0, end) {
			t.Errorf("%s window accepted", name)
		}
	}
	// Real clock readings carry a monotonic reading; the wall and
	// monotonic lengths agree when the clock was not stepped.
	now := time.Now()
	if !publishableWindow(now, now.Add(30*time.Second)) {
		t.Fatal("window with monotonic readings rejected")
	}
}
