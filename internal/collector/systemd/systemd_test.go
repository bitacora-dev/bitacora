package systemd

import (
	"context"
	"errors"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

// fakeBus is an in-memory systemd: units as ListUnitsByPatterns would return
// them, and per object path, per interface, the GetAll result.
type fakeBus struct {
	units   []Unit
	props   map[string]map[string]map[string]any
	listErr error
	propErr map[string]error // by path

	lists    int
	getAlls  map[string]int // by interface
	closed   int
	onGetAll func()
}

func newFakeBus() *fakeBus {
	return &fakeBus{props: map[string]map[string]map[string]any{}, getAlls: map[string]int{}, propErr: map[string]error{}}
}

func (b *fakeBus) ListUnits(ctx context.Context) ([]Unit, error) {
	b.lists++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b.listErr != nil {
		return nil, b.listErr
	}
	return append([]Unit(nil), b.units...), nil
}

func (b *fakeBus) Properties(ctx context.Context, path, iface string) (map[string]any, error) {
	b.getAlls[iface]++
	if b.onGetAll != nil {
		b.onGetAll()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := b.propErr[path]; err != nil {
		return nil, err
	}
	p, ok := b.props[path][iface]
	if !ok {
		return nil, errors.New("org.freedesktop.DBus.Error.UnknownObject")
	}
	out := make(map[string]any, len(p))
	for k, v := range p {
		out[k] = v
	}
	return out, nil
}

func (b *fakeBus) Close() error { b.closed++; return nil }

func (b *fakeBus) set(path, iface string, props map[string]any) {
	if b.props[path] == nil {
		b.props[path] = map[string]map[string]any{}
	}
	b.props[path][iface] = props
}

func (b *fakeBus) update(path, iface string, changes map[string]any) {
	for k, v := range changes {
		b.props[path][iface][k] = v
	}
}

func (b *fakeBus) setRow(name, active, sub string) {
	for i := range b.units {
		if b.units[i].Name == name {
			b.units[i].ActiveState, b.units[i].SubState = active, sub
		}
	}
}

func invID(last byte) []byte {
	id := make([]byte, 16)
	id[0], id[15] = 0xab, last
	return id
}

// usec is a realtime µs timestamp in systemd's encoding.
func usec(t time.Time) uint64 { return uint64(t.UnixMicro()) }

var t0 = time.Date(2026, 12, 6, 3, 0, 0, 0, time.UTC)

const (
	backupTimerPath   = "/org/freedesktop/systemd1/unit/backup_2etimer"
	backupServicePath = "/org/freedesktop/systemd1/unit/backup_2eservice"
	aptTimerPath      = "/org/freedesktop/systemd1/unit/apt_2ddaily_2etimer"
	aptServicePath    = "/org/freedesktop/systemd1/unit/apt_2ddaily_2eservice"
	sshPath           = "/org/freedesktop/systemd1/unit/ssh_2eservice"
)

// host builds a fake host with:
//   - backup.timer (operator) → backup.service, which last ran 03:00–03:05
//     and failed with exit status 3;
//   - apt-daily.timer (vendor) → apt-daily.service, which never ran;
//   - ssh.service (vendor, not timer-triggered), running.
func host() *fakeBus {
	b := newFakeBus()
	b.units = []Unit{
		{Name: "backup.timer", Description: "Nightly backup", LoadState: "loaded", ActiveState: "active", SubState: "waiting", Path: backupTimerPath},
		{Name: "backup.service", Description: "Backup", LoadState: "loaded", ActiveState: "failed", SubState: "failed", Path: backupServicePath},
		{Name: "apt-daily.timer", Description: "Daily apt", LoadState: "loaded", ActiveState: "active", SubState: "waiting", Path: aptTimerPath},
		{Name: "apt-daily.service", Description: "apt", LoadState: "loaded", ActiveState: "inactive", SubState: "dead", Path: aptServicePath},
		{Name: "ssh.service", Description: "OpenSSH", LoadState: "loaded", ActiveState: "active", SubState: "running", Path: sshPath},
	}
	b.set(backupTimerPath, ifaceUnit, map[string]any{"FragmentPath": "/etc/systemd/system/backup.timer", "InvocationID": invID(1)})
	b.set(backupTimerPath, ifaceTimer, map[string]any{
		"Unit":                   "backup.service",
		"TimersCalendar":         [][]any{{"OnCalendar", "*-*-* 03:00:00", uint64(0)}},
		"TimersMonotonic":        [][]any{},
		"LastTriggerUSec":        usec(t0),
		"NextElapseUSecRealtime": usec(t0.Add(24 * time.Hour)),
		"Persistent":             true,
	})
	b.set(backupServicePath, ifaceUnit, map[string]any{
		"FragmentPath": "/etc/systemd/system/backup.service",
		"InvocationID": invID(2),
		// systemd stamps ExecMainStartTimestamp at fork time, before the
		// unit records leaving inactive (observed on systemd 255).
		"InactiveExitTimestamp":  usec(t0.Add(467 * time.Microsecond)),
		"InactiveEnterTimestamp": usec(t0.Add(5 * time.Minute)),
	})
	b.set(backupServicePath, ifaceService, map[string]any{
		"Type":                   "oneshot",
		"Result":                 "exit-code",
		"ExecMainStartTimestamp": usec(t0),
		"ExecMainExitTimestamp":  usec(t0.Add(5 * time.Minute)),
		"ExecMainCode":           int32(cldExited),
		"ExecMainStatus":         int32(3),
		"ControlGroup":           "",
	})
	b.set(aptTimerPath, ifaceUnit, map[string]any{"FragmentPath": "/usr/lib/systemd/system/apt-daily.timer"})
	b.set(aptTimerPath, ifaceTimer, map[string]any{
		"Unit":                   "apt-daily.service",
		"TimersCalendar":         [][]any{{"OnCalendar", "*-*-* 6,18:00", uint64(0)}},
		"TimersMonotonic":        [][]any{{"OnBootUSec", uint64(15 * time.Minute / time.Microsecond), uint64(0)}},
		"LastTriggerUSec":        uint64(0),
		"NextElapseUSecRealtime": usec(t0.Add(3 * time.Hour)),
		"Persistent":             false,
	})
	b.set(aptServicePath, ifaceUnit, map[string]any{"FragmentPath": "/lib/systemd/system/apt-daily.service", "InvocationID": []byte{}})
	b.set(aptServicePath, ifaceService, map[string]any{"Type": "oneshot", "Result": "success", "ExecMainStatus": int32(0)})
	b.set(sshPath, ifaceUnit, map[string]any{"FragmentPath": "/usr/lib/systemd/system/ssh.service", "InvocationID": invID(9), "InactiveExitTimestamp": usec(t0.Add(-48 * time.Hour))})
	b.set(sshPath, ifaceService, map[string]any{
		"Type": "notify", "Result": "success", "ExecMainStartTimestamp": usec(t0.Add(-48 * time.Hour)),
		"ExecMainCode": int32(0), "ExecMainStatus": int32(0), "ControlGroup": "/system.slice/ssh.service",
	})
	return b
}

type recordingSink struct {
	inventories []schema.Inventory
	jobs        []schema.Job
	appendErr   error
}

func (s *recordingSink) Gauge(string, float64, collector.Labels)   {}
func (s *recordingSink) Counter(string, float64, collector.Labels) {}
func (s *recordingSink) Event(collector.Event)                     {}
func (s *recordingSink) LogLines(string, []collector.LogLine)      {}
func (s *recordingSink) Inventory(inv collector.Inventory) {
	s.inventories = append(s.inventories, inv)
}
func (s *recordingSink) AppendJob(j schema.Job) error {
	if s.appendErr != nil {
		return s.appendErr
	}
	s.jobs = append(s.jobs, j)
	return nil
}

func (s *recordingSink) last(kind schema.InventoryKind) (schema.Inventory, bool) {
	for i := len(s.inventories) - 1; i >= 0; i-- {
		if s.inventories[i].Kind == kind {
			return s.inventories[i], true
		}
	}
	return schema.Inventory{}, false
}

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func newCollector(t *testing.T, bus *fakeBus, cursorPath string, clk *clock) *Collector {
	t.Helper()
	c := New()
	c.dial = func(context.Context) (Bus, error) { return bus, nil }
	c.now = clk.Now
	if err := c.Init(context.Background(), collector.Config{CursorConfigKey: cursorPath}, &collector.HostInfo{ID: "host-a"}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	return c
}

func collect(t *testing.T, c *Collector, sink collector.Sink) {
	t.Helper()
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("Collect: %v", err)
	}
}

func item(t *testing.T, inv schema.Inventory, id string) schema.InventoryItem {
	t.Helper()
	for _, it := range inv.Items {
		if it.ID == id {
			return it
		}
	}
	t.Fatalf("inventory %s has no item %q: %+v", inv.Kind, id, inv.Items)
	return schema.InventoryItem{}
}

func TestCollect_PublishesEveryTimerAndServiceWithOrigin(t *testing.T) {
	bus := host()
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "cursor.json"), clk)
	sink := &recordingSink{}
	collect(t, c, sink)

	timers, ok := sink.last(schema.InventorySystemdTimer)
	if !ok || len(timers.Items) != 2 || timers.HostID != "host-a" || timers.Schema != schema.CurrentSchemaVersion {
		t.Fatalf("timer inventory = %+v", timers)
	}
	if err := timers.Validate(); err != nil {
		t.Fatalf("timer inventory invalid: %v", err)
	}
	backup := item(t, timers, "backup.timer").Attrs
	want := map[string]string{
		"description":   "Nightly backup",
		"load_state":    "loaded",
		"active_state":  "active",
		"sub_state":     "waiting",
		"fragment_path": "/etc/systemd/system/backup.timer",
		"origin":        OriginOperator,
		"unit":          "backup.service",
		"calendar":      "OnCalendar=*-*-* 03:00:00",
		"last_trigger":  "2026-12-06T03:00:00Z",
		"next_elapse":   "2026-12-07T03:00:00Z",
		"persistent":    "true",
	}
	for k, v := range want {
		if backup[k] != v {
			t.Errorf("backup.timer %s = %q, want %q", k, backup[k], v)
		}
	}
	if _, ok := backup["monotonic"]; ok {
		t.Errorf("a timer without monotonic triggers must not carry an empty monotonic attr: %+v", backup)
	}
	apt := item(t, timers, "apt-daily.timer").Attrs
	if apt["origin"] != OriginVendor || apt["monotonic"] != "OnBootUSec=15m0s" || apt["persistent"] != "false" {
		t.Errorf("apt-daily.timer attrs = %+v", apt)
	}
	if _, ok := apt["last_trigger"]; ok {
		t.Errorf("a timer that never fired must not report a last trigger: %+v", apt)
	}

	services, ok := sink.last(schema.InventorySystemdService)
	if !ok || len(services.Items) != 3 {
		t.Fatalf("service inventory = %+v", services)
	}
	svc := item(t, services, "backup.service").Attrs
	wantSvc := map[string]string{
		"origin":           OriginOperator,
		"type":             "oneshot",
		"result":           "exit-code",
		"active_state":     "failed",
		"exec_main_start":  "2026-12-06T03:00:00Z",
		"exec_main_exit":   "2026-12-06T03:05:00Z",
		"exec_main_status": "3",
		"invocation_id":    "ab000000000000000000000000000002",
	}
	for k, v := range wantSvc {
		if svc[k] != v {
			t.Errorf("backup.service %s = %q, want %q", k, svc[k], v)
		}
	}
	aptSvc := item(t, services, "apt-daily.service").Attrs
	if aptSvc["origin"] != OriginVendor {
		t.Errorf("/lib/systemd/system must be vendor, got %q", aptSvc["origin"])
	}
	if _, ok := aptSvc["exec_main_status"]; ok {
		t.Errorf("a service that never ran must not report an exit status: %+v", aptSvc)
	}
	if _, ok := aptSvc["invocation_id"]; ok {
		t.Errorf("a service that never ran has no invocation: %+v", aptSvc)
	}
	ssh := item(t, services, "ssh.service").Attrs
	if ssh["control_group"] != "/system.slice/ssh.service" || ssh["type"] != "notify" {
		t.Errorf("ssh.service attrs = %+v", ssh)
	}
}

func TestUnitOrigin(t *testing.T) {
	cases := map[string]string{
		"/etc/systemd/system/backup.service":      OriginOperator,
		"/usr/lib/systemd/system/ssh.service":     OriginVendor,
		"/lib/systemd/system/apt-daily.service":   OriginVendor,
		"/run/systemd/generator/foo.service":      OriginOther,
		"/etc/systemd/system.control/foo.service": OriginOther,
		"": OriginOther,
		"/usr/local/lib/systemd/system/x.service": OriginOther,
		"/etc/systemd/systemd-evil/x.service":     OriginOther,
	}
	for path, want := range cases {
		if got := unitOrigin(path); got != want {
			t.Errorf("unitOrigin(%q) = %q, want %q", path, got, want)
		}
	}
}

func TestCollect_EmitsOneJobPerFinishedTimerInvocation(t *testing.T) {
	bus := host()
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "cursor.json"), clk)
	sink := &recordingSink{}
	collect(t, c, sink)

	if len(sink.jobs) != 1 {
		t.Fatalf("want exactly the backup job (apt-daily never ran, ssh has no timer), got %+v", sink.jobs)
	}
	job := sink.jobs[0]
	if err := job.Validate(); err != nil {
		t.Fatalf("job invalid: %v", err)
	}
	if job.JobName != "backup" || job.HostID != "host-a" || job.Trigger != JobTrigger {
		t.Errorf("job identity = %+v", job)
	}
	if job.ID != jobID("host-a", "backup.service", "ab000000000000000000000000000002") {
		t.Errorf("job ID %q is not derived from host + unit + InvocationID", job.ID)
	}
	if !job.StartedAt.Equal(t0) || !job.FinishedAt.Equal(t0.Add(5*time.Minute)) || job.DurationSecond != 300 {
		t.Errorf("job span = %s..%s (%vs)", job.StartedAt, job.FinishedAt, job.DurationSecond)
	}
	if job.Status != schema.JobFailed || job.ExitCode == nil || *job.ExitCode != 3 || job.Signal != "" {
		t.Errorf("job status = %s exit=%v signal=%q", job.Status, job.ExitCode, job.Signal)
	}
	if !job.NextExpected.Equal(t0.Add(24 * time.Hour)) {
		t.Errorf("next expected = %s", job.NextExpected)
	}

	clk.now = clk.now.Add(30 * time.Second)
	collect(t, c, sink)
	if len(sink.jobs) != 1 {
		t.Fatalf("the same invocation must not be emitted twice, got %d jobs", len(sink.jobs))
	}
}

func TestCollect_DoesNotReEmitAcrossRestart(t *testing.T) {
	cursorPath := filepath.Join(t.TempDir(), "cursors", "systemd-jobs.json")
	clk := &clock{now: t0.Add(time.Hour)}
	first := &recordingSink{}
	collect(t, newCollector(t, host(), cursorPath, clk), first)
	if len(first.jobs) != 1 {
		t.Fatalf("first run jobs = %+v", first.jobs)
	}

	// A new process: fresh collector state, same cursor file.
	clk.now = clk.now.Add(time.Minute)
	restarted := &recordingSink{}
	collect(t, newCollector(t, host(), cursorPath, clk), restarted)
	if len(restarted.jobs) != 0 {
		t.Fatalf("restart re-emitted %+v", restarted.jobs)
	}
	if _, ok := restarted.last(schema.InventorySystemdService); !ok {
		t.Fatal("restart must still publish inventory")
	}
}

func TestCollect_UnitThatNeverRanProducesNoJob(t *testing.T) {
	bus := host()
	bus.units = bus.units[2:4] // apt-daily.timer and apt-daily.service only
	sink := &recordingSink{}
	collect(t, newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), &clock{now: t0}), sink)
	if len(sink.jobs) != 0 {
		t.Fatalf("a unit that never ran must produce no job, got %+v", sink.jobs)
	}
}

// A oneshot that runs and finishes between two cycles is inactive/dead both
// times: its list row does not change. The timer's LastTriggerUSec does, and
// that is what must trigger re-reading the service.
func TestCollect_RunBetweenCyclesIsSeenThroughTheTimer(t *testing.T) {
	bus := host()
	bus.setRow("backup.service", "inactive", "dead")
	bus.update(backupServicePath, ifaceService, map[string]any{"Result": "success", "ExecMainStatus": int32(0)})
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), clk)
	sink := &recordingSink{}
	collect(t, c, sink)
	if len(sink.jobs) != 1 {
		t.Fatalf("first cycle jobs = %+v", sink.jobs)
	}

	next := t0.Add(24 * time.Hour)
	bus.update(backupTimerPath, ifaceTimer, map[string]any{"LastTriggerUSec": usec(next), "NextElapseUSecRealtime": usec(next.Add(24 * time.Hour))})
	bus.update(backupServicePath, ifaceUnit, map[string]any{"InvocationID": invID(3), "InactiveExitTimestamp": usec(next), "InactiveEnterTimestamp": usec(next.Add(90 * time.Second))})
	bus.update(backupServicePath, ifaceService, map[string]any{"ExecMainStartTimestamp": usec(next), "ExecMainExitTimestamp": usec(next.Add(90 * time.Second))})
	clk.now = next.Add(2 * time.Minute) // well inside the full-refresh interval
	collect(t, c, sink)

	if len(sink.jobs) != 2 {
		t.Fatalf("the run between cycles was missed: %+v", sink.jobs)
	}
	got := sink.jobs[1]
	if got.Status != schema.JobSuccess || got.DurationSecond != 90 || got.ID == sink.jobs[0].ID {
		t.Errorf("second job = %+v", got)
	}
}

func TestCollect_RunningInvocationIsNotAJobUntilItFinishes(t *testing.T) {
	bus := host()
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), clk)
	sink := &recordingSink{}
	collect(t, c, sink) // emits the 03:00 failure
	if len(sink.jobs) != 1 {
		t.Fatalf("setup: %+v", sink.jobs)
	}

	// The next run starts: new invocation, main process running, the exit
	// timestamp reset to zero by systemd.
	next := t0.Add(24 * time.Hour)
	bus.setRow("backup.service", "activating", "start")
	bus.update(backupTimerPath, ifaceTimer, map[string]any{"LastTriggerUSec": usec(next)})
	bus.update(backupServicePath, ifaceUnit, map[string]any{"InvocationID": invID(4), "InactiveExitTimestamp": usec(next)})
	bus.update(backupServicePath, ifaceService, map[string]any{"Result": "success", "ExecMainStartTimestamp": usec(next), "ExecMainExitTimestamp": uint64(0), "ExecMainCode": int32(0), "ExecMainStatus": int32(0)})
	clk.now = next.Add(30 * time.Second)
	collect(t, c, sink)
	if len(sink.jobs) != 1 {
		t.Fatalf("a running invocation must not be a job: %+v", sink.jobs[1:])
	}
	svc := item(t, mustLast(t, sink, schema.InventorySystemdService), "backup.service").Attrs
	if svc["active_state"] != "activating" || svc["exec_main_start"] != next.Format(time.RFC3339) {
		t.Errorf("running service inventory = %+v", svc)
	}
	if _, ok := svc["exec_main_exit"]; ok {
		t.Errorf("a running service has no exit instant: %+v", svc)
	}
	if _, ok := svc["exec_main_status"]; ok {
		t.Errorf("a running service has no exit status yet: %+v", svc)
	}

	bus.setRow("backup.service", "inactive", "dead")
	bus.update(backupServicePath, ifaceUnit, map[string]any{"InactiveEnterTimestamp": usec(next.Add(10 * time.Minute))})
	bus.update(backupServicePath, ifaceService, map[string]any{"ExecMainExitTimestamp": usec(next.Add(10 * time.Minute)), "ExecMainCode": int32(cldExited)})
	clk.now = next.Add(11 * time.Minute)
	collect(t, c, sink)
	if len(sink.jobs) != 2 || sink.jobs[1].Status != schema.JobSuccess || sink.jobs[1].DurationSecond != 600 {
		t.Fatalf("finished run = %+v", sink.jobs[1:])
	}
}

func mustLast(t *testing.T, s *recordingSink, kind schema.InventoryKind) schema.Inventory {
	t.Helper()
	inv, ok := s.last(kind)
	if !ok {
		t.Fatalf("no %s inventory", kind)
	}
	return inv
}

func TestCollect_KilledBySignal(t *testing.T) {
	bus := host()
	bus.update(backupServicePath, ifaceService, map[string]any{"Result": "signal", "ExecMainCode": int32(cldKilled), "ExecMainStatus": int32(syscall.SIGKILL)})
	sink := &recordingSink{}
	collect(t, newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), &clock{now: t0.Add(time.Hour)}), sink)
	if len(sink.jobs) != 1 {
		t.Fatalf("jobs = %+v", sink.jobs)
	}
	job := sink.jobs[0]
	if job.Status != schema.JobKilled || job.Signal != syscall.SIGKILL.String() || job.ExitCode == nil || *job.ExitCode != 128+9 {
		t.Errorf("killed job = status %s signal %q exit %v", job.Status, job.Signal, job.ExitCode)
	}
}

// An invocation that failed before its main process started (ExecStartPre=
// failed) still carries the previous run's ExecMain* timestamps. Its span
// must come from the unit's own transitions, not from that older run.
func TestCollect_FailureBeforeMainProcessUsesUnitTransitions(t *testing.T) {
	bus := host()
	start := t0.Add(24 * time.Hour)
	bus.update(backupServicePath, ifaceUnit, map[string]any{
		"InvocationID":           invID(7),
		"InactiveExitTimestamp":  usec(start),
		"InactiveEnterTimestamp": usec(start.Add(2 * time.Second)),
	})
	// ExecMain* still describe the 03:00 run of the previous day.
	sink := &recordingSink{}
	collect(t, newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), &clock{now: start.Add(time.Minute)}), sink)
	if len(sink.jobs) != 1 {
		t.Fatalf("jobs = %+v", sink.jobs)
	}
	job := sink.jobs[0]
	if !job.StartedAt.Equal(start) || !job.FinishedAt.Equal(start.Add(2*time.Second)) {
		t.Errorf("span = %s..%s, want the unit's own transition times", job.StartedAt, job.FinishedAt)
	}
	// An exit code that was not observed is missing, never 0 (ADR-0034).
	if job.ExitCode != nil || job.Status != schema.JobFailed {
		t.Errorf("the previous run's exit status must not be reused: %+v", job)
	}
}

// A successful invocation whose main process was not observed (systemd
// reports no ExecMain* for this run, only the unit's own transitions) stays
// a success and carries no exit code: before ADR-0034 it was reported as
// exit 0, an observation nobody made.
func TestCollect_SuccessWithoutObservedMainProcessHasNoExitCode(t *testing.T) {
	bus := host()
	start := t0.Add(24 * time.Hour)
	bus.setRow("backup.service", "inactive", "dead")
	bus.update(backupServicePath, ifaceUnit, map[string]any{
		"InvocationID":           invID(8),
		"InactiveExitTimestamp":  usec(start),
		"InactiveEnterTimestamp": usec(start.Add(3 * time.Second)),
	})
	// Result is this invocation's verdict; ExecMain* still describe the
	// previous day's failed run (exit 3), which must not be reused.
	bus.update(backupServicePath, ifaceService, map[string]any{"Result": "success"})
	sink := &recordingSink{}
	collect(t, newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), &clock{now: start.Add(time.Minute)}), sink)
	if len(sink.jobs) != 1 {
		t.Fatalf("jobs = %+v", sink.jobs)
	}
	job := sink.jobs[0]
	if job.Status != schema.JobSuccess {
		t.Errorf("status = %s, want success from systemd's Result", job.Status)
	}
	if job.ExitCode != nil || job.Signal != "" {
		t.Errorf("an unobserved main process has no exit code or signal, got exit=%v signal=%q", job.ExitCode, job.Signal)
	}
	if !job.StartedAt.Equal(start) || !job.FinishedAt.Equal(start.Add(3*time.Second)) {
		t.Errorf("span = %s..%s, want the unit's own transition times", job.StartedAt, job.FinishedAt)
	}
}

func TestCollect_SteadyStateReadsOnlyTimersAndChangedUnits(t *testing.T) {
	bus := host()
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), clk)
	collect(t, c, &recordingSink{})

	bus.getAlls = map[string]int{}
	bus.lists = 0
	clk.now = clk.now.Add(30 * time.Second)
	collect(t, c, &recordingSink{})
	if bus.lists != 1 || bus.getAlls[ifaceTimer] != 2 || bus.getAlls[ifaceUnit] != 0 || bus.getAlls[ifaceService] != 0 {
		t.Fatalf("steady cycle: lists=%d getAll=%v, want 1 list and only the 2 timer reads", bus.lists, bus.getAlls)
	}

	bus.getAlls = map[string]int{}
	bus.setRow("ssh.service", "deactivating", "stop-sigterm")
	clk.now = clk.now.Add(30 * time.Second)
	collect(t, c, &recordingSink{})
	if bus.getAlls[ifaceUnit] != 1 || bus.getAlls[ifaceService] != 1 {
		t.Fatalf("a changed row must re-read exactly that unit: %v", bus.getAlls)
	}

	bus.getAlls = map[string]int{}
	clk.now = clk.now.Add(fullRefreshInterval)
	collect(t, c, &recordingSink{})
	if bus.getAlls[ifaceUnit] != 5 || bus.getAlls[ifaceService] != 0 {
		t.Fatalf("the periodic full refresh must re-read every Unit interface and no Service one: %v", bus.getAlls)
	}
}

// A service that restarted between two cycles is active/running both times:
// its row does not change. The full refresh's Unit read shows the new
// InvocationID, and only then is the Service interface read again.
func TestCollect_FullRefreshRereadsServiceWhoseInvocationTurnedOver(t *testing.T) {
	bus := host()
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), clk)
	collect(t, c, &recordingSink{})

	restarted := t0.Add(2 * time.Hour)
	bus.update(sshPath, ifaceUnit, map[string]any{"InvocationID": invID(10), "InactiveExitTimestamp": usec(restarted)})
	bus.update(sshPath, ifaceService, map[string]any{"ExecMainStartTimestamp": usec(restarted)})
	bus.getAlls = map[string]int{}
	clk.now = clk.now.Add(fullRefreshInterval)
	sink := &recordingSink{}
	collect(t, c, sink)
	if bus.getAlls[ifaceService] != 1 {
		t.Fatalf("only the restarted service's Service interface must be re-read: %v", bus.getAlls)
	}
	ssh := item(t, mustLast(t, sink, schema.InventorySystemdService), "ssh.service").Attrs
	if ssh["invocation_id"] != "ab00000000000000000000000000000a" || ssh["exec_main_start"] != restarted.Format(time.RFC3339) {
		t.Fatalf("restarted service attrs = %+v", ssh)
	}
}

func TestCollect_ListFailurePublishesNothingAndRedials(t *testing.T) {
	bus := host()
	bus.listErr = errors.New("connection reset")
	dials := 0
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), &clock{now: t0})
	c.dial = func(context.Context) (Bus, error) { dials++; return bus, nil }
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err == nil {
		t.Fatal("a failed list must fail the cycle")
	}
	if len(sink.inventories) != 0 || len(sink.jobs) != 0 {
		t.Fatalf("nothing may be published from a failed cycle: %+v", sink)
	}
	if bus.closed != 1 {
		t.Fatalf("the broken connection must be closed, closed=%d", bus.closed)
	}
	bus.listErr = nil
	collect(t, c, sink)
	if dials != 2 {
		t.Fatalf("the next cycle must dial again, dials=%d", dials)
	}
}

func TestCollect_NoBusIsAnErrorNotAPanic(t *testing.T) {
	c := newCollector(t, host(), filepath.Join(t.TempDir(), "c.json"), &clock{now: t0})
	c.dial = func(context.Context) (Bus, error) { return nil, errors.New("no such file or directory") }
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err == nil {
		t.Fatal("want an error the runtime can back off on")
	}
	if len(sink.inventories) != 0 {
		t.Fatal("no inventory without a bus")
	}
}

// A cycle cancelled half-way must not publish the units it had read: the
// hub would replace the full snapshot with a partial one (see the vm
// collector for the same rule).
func TestCollect_CancelledCyclePublishesNothing(t *testing.T) {
	bus := host()
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	bus.onGetAll = func() {
		calls++
		if calls == 3 {
			cancel()
		}
	}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), &clock{now: t0})
	sink := &recordingSink{}
	if err := c.Collect(ctx, sink); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if len(sink.inventories) != 0 || len(sink.jobs) != 0 {
		t.Fatalf("partial cycle published %+v", sink)
	}
}

// A unit unloaded between the list and its property read keeps the cycle
// alive: it is published with what is known instead of failing everything.
func TestCollect_OneUnreadableUnitDoesNotFailTheCycle(t *testing.T) {
	bus := host()
	bus.propErr[sshPath] = errors.New("org.freedesktop.DBus.Error.UnknownObject")
	sink := &recordingSink{}
	collect(t, newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), &clock{now: t0}), sink)
	ssh := item(t, mustLast(t, sink, schema.InventorySystemdService), "ssh.service").Attrs
	if ssh["active_state"] != "active" || ssh["description"] != "OpenSSH" {
		t.Fatalf("unreadable unit attrs = %+v", ssh)
	}
	if _, ok := ssh["origin"]; ok {
		t.Fatalf("an unread FragmentPath must not be guessed into an origin: %+v", ssh)
	}
	if _, ok := ssh["exec_main_status"]; ok {
		t.Fatalf("an unread status must be absent, not 0: %+v", ssh)
	}
}

func TestCollect_CursorAdvancesOnlyWhenTheJobIsDurable(t *testing.T) {
	cursorPath := filepath.Join(t.TempDir(), "c.json")
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, host(), cursorPath, clk)
	failing := &recordingSink{appendErr: errors.New("disk full")}
	if err := c.Collect(context.Background(), failing); err == nil {
		t.Fatal("a job that did not reach the buffer must be reported")
	}
	ok := &recordingSink{}
	clk.now = clk.now.Add(30 * time.Second)
	collect(t, c, ok)
	if len(ok.jobs) != 1 {
		t.Fatalf("the job must be retried once the buffer accepts it, got %+v", ok.jobs)
	}
}

func TestJobID_IsDeterministicAndScoped(t *testing.T) {
	a := jobID("host-a", "backup.service", "x")
	if a != jobID("host-a", "backup.service", "x") {
		t.Fatal("same invocation, different IDs")
	}
	for _, other := range []string{jobID("host-b", "backup.service", "x"), jobID("host-a", "other.service", "x"), jobID("host-a", "backup.service", "y")} {
		if other == a {
			t.Fatal("job IDs must differ by host, unit and invocation")
		}
	}
}

func TestJobStatus(t *testing.T) {
	cases := map[string]schema.JobStatus{
		"success":         schema.JobSuccess,
		"exit-code":       schema.JobFailed,
		"timeout":         schema.JobTimeout,
		"signal":          schema.JobKilled,
		"core-dump":       schema.JobKilled,
		"oom-kill":        schema.JobKilled,
		"watchdog":        schema.JobKilled,
		"start-limit-hit": schema.JobFailed,
		"":                schema.JobFailed,
	}
	for result, want := range cases {
		if got := jobStatus(result); got != want {
			t.Errorf("jobStatus(%q) = %s, want %s", result, got, want)
		}
	}
}

func TestInvocationID(t *testing.T) {
	if got := invocationID(make([]byte, 16)); got != "" {
		t.Errorf("all-zero invocation ID must be empty, got %q", got)
	}
	if got := invocationID([]byte{1, 2}); got != "" {
		t.Errorf("short invocation ID must be empty, got %q", got)
	}
	if got := invocationID(invID(0x2a)); got != "ab00000000000000000000000000002a" {
		t.Errorf("invocationID = %q", got)
	}
}

func TestCursor_CorruptFileIsAFreshStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.json")
	if err := saveCursor(path, map[string]string{"a.service": "1"}); err != nil {
		t.Fatal(err)
	}
	got, err := loadCursor(path)
	if err != nil || got["a.service"] != "1" {
		t.Fatalf("round trip = %v, %v", got, err)
	}
	if err := writeFile(path, "{not json"); err != nil {
		t.Fatal(err)
	}
	got, err = loadCursor(path)
	if err != nil || len(got) != 0 {
		t.Fatalf("corrupt cursor = %v, %v", got, err)
	}
}

// The timer elapses (LastTriggerUSec moves) while the service's start is
// still queued: read at that instant the service shows its previous
// invocation. A short run then ends before the next cycle with the same
// failed/failed row. The watch started by the timer must still catch it.
func TestCollect_TimerFiredBeforeServiceStartedIsStillCaught(t *testing.T) {
	bus := host()
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), clk)
	sink := &recordingSink{}
	collect(t, c, sink) // emits the 03:00 failure
	if len(sink.jobs) != 1 {
		t.Fatalf("setup: %+v", sink.jobs)
	}

	next := t0.Add(24 * time.Hour)
	bus.update(backupTimerPath, ifaceTimer, map[string]any{"LastTriggerUSec": usec(next)})
	clk.now = next.Add(10 * time.Millisecond)
	collect(t, c, sink) // the timer fired; the service has not started yet
	if len(sink.jobs) != 1 {
		t.Fatalf("nothing new has finished yet: %+v", sink.jobs[1:])
	}

	// The run happens and fails again between this cycle and the next.
	bus.update(backupServicePath, ifaceUnit, map[string]any{"InvocationID": invID(5), "InactiveExitTimestamp": usec(next.Add(time.Second)), "InactiveEnterTimestamp": usec(next.Add(3 * time.Second))})
	bus.update(backupServicePath, ifaceService, map[string]any{"ExecMainStartTimestamp": usec(next.Add(time.Second)), "ExecMainExitTimestamp": usec(next.Add(3 * time.Second))})
	clk.now = next.Add(30 * time.Second)
	collect(t, c, sink)
	if len(sink.jobs) != 2 {
		t.Fatalf("the run after the timer fired was missed: %+v", sink.jobs)
	}
	if got := sink.jobs[1]; got.ExitCode == nil || *got.ExitCode != 3 || got.DurationSecond != 2 {
		t.Errorf("second run = %+v", got)
	}

	// The watch ended with that run: the next cycle is a steady one again.
	bus.getAlls = map[string]int{}
	clk.now = clk.now.Add(30 * time.Second)
	collect(t, c, sink)
	if bus.getAlls[ifaceService] != 0 {
		t.Fatalf("the watch must stop once the new invocation finished: %v", bus.getAlls)
	}
}

// A timer that fires but whose service never starts (a failed Condition=)
// is watched for a bounded number of cycles, not forever.
func TestCollect_WatchIsBounded(t *testing.T) {
	bus := host()
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), clk)
	collect(t, c, &recordingSink{})
	bus.update(backupTimerPath, ifaceTimer, map[string]any{"LastTriggerUSec": usec(t0.Add(time.Hour))})
	reads := 0
	for i := 0; i < watchCycles+3; i++ {
		bus.getAlls = map[string]int{}
		clk.now = clk.now.Add(time.Second) // stay inside the full-refresh interval
		collect(t, c, &recordingSink{})
		reads += bus.getAlls[ifaceService]
	}
	if reads != watchCycles {
		t.Fatalf("service re-read %d times after one firing, want %d", reads, watchCycles)
	}
}

func countKind(s *recordingSink, kind schema.InventoryKind) int {
	n := 0
	for _, inv := range s.inventories {
		if inv.Kind == kind {
			n++
		}
	}
	return n
}

// An unchanged snapshot is not resent every cycle (ADR-0024: the service
// snapshot of a real host is tens of KB); a change is sent the cycle it is
// seen, only for the kind that changed; an unchanged one is resent once
// republishInterval has passed so the hub never holds a stale reported_at
// for longer than that.
func TestCollect_PublishesOnChangeAndPeriodically(t *testing.T) {
	bus := host()
	clk := &clock{now: t0.Add(time.Hour)}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "c.json"), clk)
	sink := &recordingSink{}
	collect(t, c, sink)
	if countKind(sink, schema.InventorySystemdTimer) != 1 || countKind(sink, schema.InventorySystemdService) != 1 {
		t.Fatalf("the first cycle publishes both kinds: %d inventories", len(sink.inventories))
	}

	clk.now = clk.now.Add(30 * time.Second)
	collect(t, c, sink)
	if len(sink.inventories) != 2 {
		t.Fatalf("an unchanged cycle must not resend: %d inventories", len(sink.inventories))
	}

	bus.setRow("ssh.service", "deactivating", "stop-sigterm")
	clk.now = clk.now.Add(30 * time.Second)
	collect(t, c, sink)
	if countKind(sink, schema.InventorySystemdService) != 2 || countKind(sink, schema.InventorySystemdTimer) != 1 {
		t.Fatalf("only the changed kind is resent: timers=%d services=%d",
			countKind(sink, schema.InventorySystemdTimer), countKind(sink, schema.InventorySystemdService))
	}
	if got := item(t, mustLast(t, sink, schema.InventorySystemdService), "ssh.service").Attrs["active_state"]; got != "deactivating" {
		t.Fatalf("resent snapshot carries the change, got %q", got)
	}

	clk.now = clk.now.Add(republishInterval)
	collect(t, c, sink)
	if countKind(sink, schema.InventorySystemdTimer) != 2 || countKind(sink, schema.InventorySystemdService) != 3 {
		t.Fatalf("both kinds are resent after %s: timers=%d services=%d", republishInterval,
			countKind(sink, schema.InventorySystemdTimer), countKind(sink, schema.InventorySystemdService))
	}
	if last := mustLast(t, sink, schema.InventorySystemdTimer); !last.ReportedAt.Equal(clk.now) {
		t.Fatalf("a resent snapshot is stamped with the cycle that sent it: %s", last.ReportedAt)
	}
}

func TestItemsDigest_IgnoresAttrOrderButNotValues(t *testing.T) {
	a := []schema.InventoryItem{{ID: "x", Name: "x", Attrs: schema.Labels{"a": "1", "b": "2"}}}
	b := []schema.InventoryItem{{ID: "x", Name: "x", Attrs: schema.Labels{"b": "2", "a": "1"}}}
	if itemsDigest(a) != itemsDigest(b) {
		t.Fatal("the same attributes must give the same digest")
	}
	moved := []schema.InventoryItem{{ID: "x", Name: "x", Attrs: schema.Labels{"a": "12", "b": ""}}}
	if itemsDigest(a) == itemsDigest(moved) {
		t.Fatal("a value moving between attributes must change the digest")
	}
}

func TestCollect_EscapedUnitNamesPassThroughUntouched(t *testing.T) {
	// systemd escapes "-" in path-derived names as \x2d, and instance and
	// device units carry "@" and ":". The name is an identifier the hub joins
	// on, so it must be published byte for byte, never unescaped or cleaned.
	names := []string{
		`systemd-fsck@dev-disk-by\x2duuid-0a1b.service`,
		`getty@tty1.service`,
		`systemd-backlight@backlight:intel_backlight.service`,
	}
	bus := newFakeBus()
	for i, name := range names {
		path := "/org/freedesktop/systemd1/unit/escaped_" + string(rune('a'+i))
		bus.units = append(bus.units, Unit{Name: name, Description: "d", LoadState: "loaded", ActiveState: "active", SubState: "running", Path: path})
		bus.set(path, ifaceUnit, map[string]any{"FragmentPath": "/usr/lib/systemd/system/x.service"})
		bus.set(path, ifaceService, map[string]any{"Type": "simple", "Result": "success"})
	}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "cursor.json"), &clock{now: t0})
	sink := &recordingSink{}
	collect(t, c, sink)

	services, ok := sink.last(schema.InventorySystemdService)
	if !ok || len(services.Items) != len(names) {
		t.Fatalf("service inventory = %+v", services)
	}
	if err := services.Validate(); err != nil {
		t.Fatalf("service inventory invalid: %v", err)
	}
	for _, name := range names {
		if it := item(t, services, name); it.Name != name {
			t.Errorf("item %q published with name %q", name, it.Name)
		}
	}
}
