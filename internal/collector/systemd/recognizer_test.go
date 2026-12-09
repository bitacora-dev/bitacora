package systemd

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// installerUnitName mirrors how the runner's installer names the service
// (actions/runner, src/Runner.Listener/Configuration/ServiceControlManager.cs,
// CalculateServiceName, with the Linux limits), with the random suffix fixed.
func installerUnitName(repoOrOrg, runner string, random int) string {
	scope := regexp.MustCompile(`[^0-9a-zA-Z._\-]`).ReplaceAllString(repoOrOrg, "-")
	unit := fmt.Sprintf("actions.runner.%s.%s.service", scope, runner)
	if len(unit) > runnerMaxUnitLen {
		exceeded := len(unit) - runnerMaxUnitLen + 5
		short := scope
		if len(short) > runnerMaxScopeLen {
			short = short[:runnerMaxScopeLen]
		}
		exceeded -= len(scope) - len(short)
		name := runner
		if exceeded > 0 {
			name = runner[:len(runner)-exceeded]
		}
		unit = fmt.Sprintf("actions.runner.%s.%s-%d.service", short, name, random)
	}
	// The service script turns spaces into underscores.
	return strings.ReplaceAll(unit, " ", "_")
}

func TestParseRunnerUnit(t *testing.T) {
	longRunner := strings.Repeat("r", 120)
	longRepo := "acme/" + strings.Repeat("w", 140)
	tests := []struct {
		name         string
		unit         string
		id           string
		scope, rname string
		ok           bool
	}{
		{"plain", installerUnitName("acme/widgets", "build-01", 0), "acme-widgets.build-01", "acme-widgets", "build-01", true},
		// Dashes in owner and repository: the scope is kept whole, never
		// split on a dash.
		{"dashes", installerUnitName("my-org/my-repo-name", "runner-a", 0), "my-org-my-repo-name.runner-a", "my-org-my-repo-name", "runner-a", true},
		// An organisation runner has no repository part at all.
		{"organisation", installerUnitName("my-org", "runner-a", 0), "my-org.runner-a", "my-org", "runner-a", true},
		{"underscores", installerUnitName("my_org/my_repo", "build_01", 0), "my_org-my_repo.build_01", "my_org-my_repo", "build_01", true},
		// The installer keeps dots in the scope and the runner name may have
		// them: with more than one dot the boundary is unknown, so only the
		// raw id is reported.
		{"dotted repository", installerUnitName("acme/my.repo", "build-01", 0), "acme-my.repo.build-01", "", "", true},
		{"dotted runner name", installerUnitName("acme/widgets", "host.example.com", 0), "acme-widgets.host.example.com", "", "", true},
		{"dotted repository and runner name", installerUnitName("acme/site.com", "host.lan", 0), "acme-site.com.host.lan", "", "", true},
		{"dotted organisation", installerUnitName("acme.io", "build-01", 0), "acme.io.build-01", "", "", true},
		// Shortened by the installer: the name (and maybe the scope) is a
		// truncated form with a random suffix, not the real value.
		{"truncated runner name", installerUnitName("acme/widgets", longRunner, 4821), "acme-widgets." + longRunner[:len(longRunner)-(len("actions.runner.acme-widgets..service")+len(longRunner)-runnerMaxUnitLen+5)] + "-4821", "", "", true},
		{"truncated scope", installerUnitName(longRepo, "build-01", 1000), "acme-" + strings.Repeat("w", runnerMaxScopeLen-5) + ".build-01-1000", "", "", true},
		// A short name that merely ends in four digits is not shortened.
		{"numeric suffix without truncation", installerUnitName("acme/widgets", "build-2024", 0), "acme-widgets.build-2024", "acme-widgets", "build-2024", true},
		{"no dot", "actions.runner.acme-widgets.service", "", "", "", false},
		{"empty scope", "actions.runner..name.service", "", "", "", false},
		{"empty name", "actions.runner.scope..service", "", "", "", false},
		{"template instance", "actions.runner.scope.name@1.service", "", "", "", false},
		{"timer", "actions.runner.scope.name.timer", "", "", "", false},
		{"other service", "ssh.service", "", "", "", false},
		{"prefix inside", "my-actions.runner.scope.name.service", "", "", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseRunnerUnit(tc.unit)
			if ok != tc.ok || got.id != tc.id || got.scope != tc.scope || got.name != tc.rname {
				t.Errorf("parseRunnerUnit(%q) = %+v, %v; want id %q, scope %q, name %q, %v", tc.unit, got, ok, tc.id, tc.scope, tc.rname, tc.ok)
			}
		})
	}
}

func TestInstallerUnitNameShortensLikeTheInstaller(t *testing.T) {
	// The oracle above must actually produce shortened names, or the
	// truncation rows prove nothing.
	if got := installerUnitName("acme/widgets", strings.Repeat("r", 120), 4821); len(got) != runnerMaxUnitLen || !strings.HasSuffix(got, "-4821.service") {
		t.Fatalf("truncated runner name: %q (%d)", got, len(got))
	}
	got := installerUnitName("acme/"+strings.Repeat("w", 140), "build-01", 1000)
	if len(got) >= runnerMaxUnitLen || !strings.HasSuffix(got, ".build-01-1000.service") {
		t.Fatalf("truncated scope: %q (%d)", got, len(got))
	}
}

func TestCgroupDirRejectsMalformedControlGroups(t *testing.T) {
	root := "/sys/fs/cgroup"
	valid := map[string]string{
		"/system.slice/actions.runner.a-b.r.service":    "/sys/fs/cgroup/system.slice/actions.runner.a-b.r.service",
		`/system.slice/actions.runner.a\x2db.r.service`: `/sys/fs/cgroup/system.slice/actions.runner.a\x2db.r.service`,
	}
	for cg, want := range valid {
		got, err := cgroupDir(root, cg)
		if err != nil || got != want {
			t.Errorf("cgroupDir(%q) = %q, %v; want %q", cg, got, err, want)
		}
	}
	for _, cg := range []string{
		"", "/", "system.slice/x.service", "/system.slice/../../../etc", "/..", "/a/./b",
		"/a//b", "/a/b/", "/a/\x00/b", "/" + strings.Repeat("a", maxPathLen),
	} {
		if got, err := cgroupDir(root, cg); err == nil || !errors.Is(err, errRunnerUnreadable) {
			t.Errorf("cgroupDir(%q) = %q, %v; want rejection", cg, got, err)
		}
	}
}

// fakeProcTree is a cgroup v2 hierarchy and a procfs, as files in a temp dir.
type fakeProcTree struct {
	cgroupRoot string
	procRoot   string
	boot       time.Time
}

func newFakeProcTree(t *testing.T, boot time.Time) *fakeProcTree {
	t.Helper()
	dir := t.TempDir()
	f := &fakeProcTree{cgroupRoot: filepath.Join(dir, "cgroup"), procRoot: filepath.Join(dir, "proc"), boot: boot}
	writeTreeFile(t, filepath.Join(f.procRoot, "stat"), fmt.Sprintf("cpu  1 2 3 4\nbtime %d\nprocesses 42\n", boot.Unix()))
	if err := os.MkdirAll(f.cgroupRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fakeProcTree) recognizer() runnerRecognizer {
	return runnerRecognizer{cgroupRoot: f.cgroupRoot, procRoot: f.procRoot}
}

func (f *fakeProcTree) setCgroup(t *testing.T, controlGroup string, pids ...int) {
	t.Helper()
	var b strings.Builder
	for _, pid := range pids {
		b.WriteString(strconv.Itoa(pid) + "\n")
	}
	writeTreeFile(t, filepath.Join(f.cgroupRoot, controlGroup, "cgroup.procs"), b.String())
}

// setProc creates /proc/<pid>/comm and, when started is not zero,
// /proc/<pid>/stat with that start time.
func (f *fakeProcTree) setProc(t *testing.T, pid int, comm string, started time.Time) {
	t.Helper()
	dir := filepath.Join(f.procRoot, strconv.Itoa(pid))
	writeTreeFile(t, filepath.Join(dir, "comm"), comm+"\n")
	if !started.IsZero() {
		ticks := started.Sub(f.boot) / (time.Second / userHZ)
		// The comm in stat carries a space and a ')' to prove the parser
		// resumes after the last parenthesis.
		writeTreeFile(t, filepath.Join(dir, "stat"), fmt.Sprintf("%d (%s x)) S 1 1 1 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 %d 0 0\n", pid, comm, ticks))
	}
}

func (f *fakeProcTree) removeProc(t *testing.T, pid int) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(f.procRoot, strconv.Itoa(pid))); err != nil {
		t.Fatal(err)
	}
}

func writeTreeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const runnerCgroup = "/system.slice/actions.runner.my-org-my-repo.build-01.service"

func TestFindWorker(t *testing.T) {
	boot := t0.Add(-time.Hour)
	tests := []struct {
		name    string
		setup   func(t *testing.T, f *fakeProcTree)
		cgroup  string
		want    int
		wantErr bool
	}{
		{
			name: "no worker",
			setup: func(t *testing.T, f *fakeProcTree) {
				f.setCgroup(t, runnerCgroup, 100)
				f.setProc(t, 100, "Runner.Listen", time.Time{})
			},
			cgroup: runnerCgroup,
		},
		{
			name: "worker present among job processes",
			setup: func(t *testing.T, f *fakeProcTree) {
				f.setCgroup(t, runnerCgroup, 900, 100, 250)
				f.setProc(t, 100, "Runner.Listen", time.Time{})
				f.setProc(t, 250, "Runner.Worker", time.Time{})
				f.setProc(t, 900, "go", time.Time{})
			},
			cgroup: runnerCgroup,
			want:   250,
		},
		{
			name: "pid that vanished after cgroup.procs was read is skipped",
			setup: func(t *testing.T, f *fakeProcTree) {
				f.setCgroup(t, runnerCgroup, 100, 101)
				f.setProc(t, 100, "Runner.Listen", time.Time{})
			},
			cgroup: runnerCgroup,
		},
		{
			name: "empty cgroup",
			setup: func(t *testing.T, f *fakeProcTree) {
				f.setCgroup(t, runnerCgroup)
			},
			cgroup: runnerCgroup,
		},
		{
			name:    "unreadable cgroup",
			setup:   func(*testing.T, *fakeProcTree) {},
			cgroup:  runnerCgroup,
			wantErr: true,
		},
		{
			name: "every process hidden (hidepid)",
			setup: func(t *testing.T, f *fakeProcTree) {
				f.setCgroup(t, runnerCgroup, 100, 250)
			},
			cgroup:  runnerCgroup,
			wantErr: true,
		},
		{
			name: "malformed cgroup.procs",
			setup: func(t *testing.T, f *fakeProcTree) {
				writeTreeFile(t, filepath.Join(f.cgroupRoot, runnerCgroup, "cgroup.procs"), "100\n../250\n")
				f.setProc(t, 100, "Runner.Listen", time.Time{})
			},
			cgroup:  runnerCgroup,
			wantErr: true,
		},
		{
			name: "malformed ControlGroup is rejected, never cleaned and read",
			setup: func(t *testing.T, f *fakeProcTree) {
				// What the traversal would reach, if it were followed:
				// a cgroup.procs one level above the cgroup root.
				writeTreeFile(t, filepath.Join(filepath.Dir(f.cgroupRoot), "cgroup.procs"), "250\n")
				f.setProc(t, 250, "Runner.Worker", time.Time{})
			},
			cgroup:  "/system.slice/../..",
			wantErr: true,
		},
		{
			name:    "no ControlGroup (properties never read)",
			setup:   func(*testing.T, *fakeProcTree) {},
			cgroup:  "",
			wantErr: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeProcTree(t, boot)
			tc.setup(t, f)
			got, err := f.recognizer().findWorker(tc.cgroup, 0)
			if (err != nil) != tc.wantErr || got != tc.want {
				t.Fatalf("findWorker = %d, %v; want %d, error %v", got, err, tc.want, tc.wantErr)
			}
			if err != nil && !errors.Is(err, errRunnerUnreadable) {
				t.Fatalf("error %v does not wrap errRunnerUnreadable", err)
			}
		})
	}
}

// failingReads makes the recognizer's reads of the given paths fail with err,
// as a read (not an open) would: the file exists and is opened, then the
// read fails. Deleting a file can only reproduce ENOENT.
func failingReads(err error, paths ...string) func(string, int64) ([]byte, error) {
	return func(path string, limit int64) ([]byte, error) {
		for _, p := range paths {
			if path == p {
				return nil, &fs.PathError{Op: "read", Path: path, Err: err}
			}
		}
		return readBounded(path, limit)
	}
}

func TestFindWorkerSkipsProcessesThatExitDuringTheScan(t *testing.T) {
	f := newFakeProcTree(t, t0.Add(-time.Hour))
	f.setCgroup(t, runnerCgroup, 100, 180, 250)
	f.setProc(t, 100, "Runner.Listen", time.Time{})
	f.setProc(t, 180, "sh", time.Time{})
	f.setProc(t, 250, "Runner.Worker", time.Time{})
	r := f.recognizer()
	// 180 exits after cgroup.procs was read: its comm opens, the read
	// returns ESRCH. The scan goes on and still finds the worker.
	r.readFile = failingReads(syscall.ESRCH, filepath.Join(f.procRoot, "180", "comm"))
	if got, err := r.findWorker(runnerCgroup, 0); err != nil || got != 250 {
		t.Fatalf("findWorker = %d, %v; want 250", got, err)
	}
	// Without a worker, the same race leaves the runner idle, not unknown.
	f.removeProc(t, 250)
	f.setCgroup(t, runnerCgroup, 100, 180)
	if got, err := r.findWorker(runnerCgroup, 0); err != nil || got != 0 {
		t.Fatalf("findWorker = %d, %v; want idle", got, err)
	}
	// The worker seen last cycle exiting the same way is not an error either.
	r.readFile = failingReads(syscall.ESRCH, filepath.Join(f.procRoot, "180", "comm"))
	if got, err := r.findWorker(runnerCgroup, 180); err != nil || got != 0 {
		t.Fatalf("findWorker(prefer gone) = %d, %v; want idle", got, err)
	}
}

func TestFindWorkerUnreadableProcessIsUnknown(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EACCES, syscall.EIO} {
		f := newFakeProcTree(t, t0.Add(-time.Hour))
		f.setCgroup(t, runnerCgroup, 100, 250)
		f.setProc(t, 100, "Runner.Listen", time.Time{})
		f.setProc(t, 250, "Runner.Worker", time.Time{})
		r := f.recognizer()
		r.readFile = failingReads(errno, filepath.Join(f.procRoot, "100", "comm"))
		if got, err := r.findWorker(runnerCgroup, 0); !errors.Is(err, errRunnerUnreadable) {
			t.Fatalf("%v: findWorker = %d, %v; want unreadable", errno, got, err)
		}
	}
}

func TestFindWorkerChecksTheKnownWorkerBeforeThePIDLimit(t *testing.T) {
	f := newFakeProcTree(t, t0.Add(-time.Hour))
	pids := make([]int, 0, maxCgroupPIDs+10)
	for pid := 1000; len(pids) < maxCgroupPIDs+10; pid++ {
		pids = append(pids, pid)
	}
	f.setCgroup(t, runnerCgroup, pids...)
	f.setProc(t, 1005, "Runner.Worker", time.Time{})
	r := f.recognizer()
	if got, err := r.findWorker(runnerCgroup, 1005); err != nil || got != 1005 {
		t.Fatalf("findWorker(known worker) = %d, %v; want 1005", got, err)
	}
	// Without a known worker, a tree that large is not scanned.
	if got, err := r.findWorker(runnerCgroup, 0); !errors.Is(err, errRunnerUnreadable) {
		t.Fatalf("findWorker = %d, %v; want unreadable", got, err)
	}
}

func TestRunnerWithAmbiguousNamePublishesOnlyItsID(t *testing.T) {
	f := newFakeProcTree(t, t0.Add(-time.Hour))
	cg := "/system.slice/actions.runner.acme-my.repo.build-01.service"
	f.setCgroup(t, cg, 100)
	f.setProc(t, 100, "Runner.Listen", time.Time{})
	st := &unitState{row: Unit{ActiveState: "active"}, service: serviceProps{ControlGroup: cg}}
	attrs, _ := f.recognizer().observe("actions.runner.acme-my.repo.build-01.service", st, nil, t0)
	if attrs[AttrRunnerID] != "acme-my.repo.build-01" || attrs[AttrRunnerActivity] != RunnerIdle {
		t.Fatalf("attrs = %v", attrs)
	}
	for _, k := range []string{AttrRunnerScope, AttrRunnerName} {
		if v, ok := attrs[k]; ok {
			t.Fatalf("%s = %q for an ambiguous unit name; want it absent (attrs %v)", k, v, attrs)
		}
	}
}

func TestProcessStart(t *testing.T) {
	boot := t0.Add(-time.Hour)
	f := newFakeProcTree(t, boot)
	started := t0.Add(-90 * time.Second).Add(250 * time.Millisecond)
	f.setProc(t, 250, "Runner.Worker", started)
	got, err := f.recognizer().processStart(250)
	if err != nil || !got.Equal(started) {
		t.Fatalf("processStart = %v, %v; want %v", got, err, started)
	}
	if _, err := f.recognizer().processStart(999); err == nil {
		t.Fatal("processStart of a missing process should fail")
	}
}

const runnerServicePath = "/org/freedesktop/systemd1/unit/actions_2erunner_2emy_2dorg_2dmy_2drepo_2ebuild_2d01_2eservice"
const runnerUnit = "actions.runner.my-org-my-repo.build-01.service"

func runnerHost(controlGroup string) *fakeBus {
	b := newFakeBus()
	b.units = []Unit{{Name: runnerUnit, Description: "GitHub Actions Runner", LoadState: "loaded", ActiveState: "active", SubState: "running", Path: runnerServicePath}}
	b.set(runnerServicePath, ifaceUnit, map[string]any{"FragmentPath": "/etc/systemd/system/" + runnerUnit, "InvocationID": invID(7), "InactiveExitTimestamp": usec(t0.Add(-24 * time.Hour))})
	b.set(runnerServicePath, ifaceService, map[string]any{"Type": "simple", "Result": "success", "ExecMainStartTimestamp": usec(t0.Add(-24 * time.Hour)), "ControlGroup": controlGroup})
	return b
}

func runnerItem(t *testing.T, sink *recordingSink) schema.InventoryItem {
	t.Helper()
	inv, ok := sink.last(schema.InventorySystemdService)
	if !ok {
		t.Fatal("no service inventory published")
	}
	for _, it := range inv.Items {
		if it.ID == runnerUnit {
			return it
		}
	}
	t.Fatalf("runner missing from %+v", inv.Items)
	return schema.InventoryItem{}
}

func TestCollectorReportsRunnerIdleBusyAndBusySince(t *testing.T) {
	boot := t0.Add(-time.Hour)
	f := newFakeProcTree(t, boot)
	bus := runnerHost(runnerCgroup)
	clk := &clock{now: t0}
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "cursor.json"), clk)
	c.recognizers = []recognizer{f.recognizer()}
	sink := &recordingSink{}

	// Idle: only the listener.
	f.setCgroup(t, runnerCgroup, 100)
	f.setProc(t, 100, "Runner.Listener", time.Time{})
	collect(t, c, sink)
	it := runnerItem(t, sink)
	want := map[string]string{
		AttrRecognizer: RecognizerGitHubActionsRunner, AttrRunnerID: "my-org-my-repo.build-01",
		AttrRunnerScope: "my-org-my-repo", AttrRunnerName: "build-01", AttrRunnerActivity: RunnerIdle,
	}
	for k, v := range want {
		if it.Attrs[k] != v {
			t.Fatalf("attr %s = %q, want %q (attrs %v)", k, it.Attrs[k], v, it.Attrs)
		}
	}
	if _, ok := it.Attrs[AttrRunnerBusySince]; ok {
		t.Fatalf("idle runner has busy_since: %v", it.Attrs)
	}

	// A job starts: busy since the worker's own start time, not the cycle.
	workerStart := t0.Add(10 * time.Second)
	clk.now = t0.Add(30 * time.Second)
	f.setCgroup(t, runnerCgroup, 100, 250, 260)
	f.setProc(t, 250, "Runner.Worker", workerStart)
	f.setProc(t, 260, "bash", time.Time{})
	collect(t, c, sink)
	it = runnerItem(t, sink)
	if it.Attrs[AttrRunnerActivity] != RunnerBusy || it.Attrs[AttrRunnerBusySince] != workerStart.Format(time.RFC3339) {
		t.Fatalf("busy runner attrs %v; want busy since %s", it.Attrs, workerStart.Format(time.RFC3339))
	}

	// Still the same worker: busy_since does not move, even with its stat
	// gone (it is only read when a new worker appears).
	clk.now = t0.Add(60 * time.Second)
	_ = os.Remove(filepath.Join(f.procRoot, "250", "stat"))
	collect(t, c, sink)
	if got := runnerItem(t, sink).Attrs[AttrRunnerBusySince]; got != workerStart.Format(time.RFC3339) {
		t.Fatalf("busy_since moved to %s", got)
	}

	// The cgroup becomes unreadable: unknown, never a guess, and the busy
	// period survives if the same worker is seen again.
	clk.now = t0.Add(90 * time.Second)
	if err := os.Rename(filepath.Join(f.cgroupRoot, "system.slice"), filepath.Join(f.cgroupRoot, "moved")); err != nil {
		t.Fatal(err)
	}
	collect(t, c, sink)
	it = runnerItem(t, sink)
	if it.Attrs[AttrRunnerActivity] != RunnerUnknown || it.Attrs[AttrRunnerBusySince] != "" {
		t.Fatalf("unreadable cgroup attrs %v; want unknown without busy_since", it.Attrs)
	}
	if err := os.Rename(filepath.Join(f.cgroupRoot, "moved"), filepath.Join(f.cgroupRoot, "system.slice")); err != nil {
		t.Fatal(err)
	}
	clk.now = t0.Add(120 * time.Second)
	collect(t, c, sink)
	if got := runnerItem(t, sink).Attrs[AttrRunnerBusySince]; got != workerStart.Format(time.RFC3339) {
		t.Fatalf("busy_since after an unknown cycle = %s", got)
	}

	// The job ends: idle, busy_since reset.
	clk.now = t0.Add(150 * time.Second)
	f.setCgroup(t, runnerCgroup, 100)
	f.removeProc(t, 250)
	f.removeProc(t, 260)
	collect(t, c, sink)
	it = runnerItem(t, sink)
	if it.Attrs[AttrRunnerActivity] != RunnerIdle || it.Attrs[AttrRunnerBusySince] != "" {
		t.Fatalf("after the job attrs %v; want idle", it.Attrs)
	}

	// The next job's worker has no readable stat: busy since the first
	// cycle it was seen.
	clk.now = t0.Add(180 * time.Second)
	f.setCgroup(t, runnerCgroup, 100, 300)
	f.setProc(t, 300, "Runner.Worker", time.Time{})
	collect(t, c, sink)
	if got := runnerItem(t, sink).Attrs[AttrRunnerBusySince]; got != clk.now.Format(time.RFC3339) {
		t.Fatalf("busy_since without stat = %s, want %s", got, clk.now.Format(time.RFC3339))
	}
}

func TestCollectorStoppedRunnerHasNoActivity(t *testing.T) {
	f := newFakeProcTree(t, t0.Add(-time.Hour))
	bus := runnerHost("")
	bus.setRow(runnerUnit, "inactive", "dead")
	c := newCollector(t, bus, filepath.Join(t.TempDir(), "cursor.json"), &clock{now: t0})
	c.recognizers = []recognizer{f.recognizer()}
	sink := &recordingSink{}
	collect(t, c, sink)
	it := runnerItem(t, sink)
	if it.Attrs[AttrRecognizer] != RecognizerGitHubActionsRunner || it.Attrs[AttrRunnerName] != "build-01" {
		t.Fatalf("stopped runner not recognized: %v", it.Attrs)
	}
	if _, ok := it.Attrs[AttrRunnerActivity]; ok {
		t.Fatalf("stopped runner reports activity: %v", it.Attrs)
	}
}

func TestCollectorMalformedControlGroupIsUnknown(t *testing.T) {
	f := newFakeProcTree(t, t0.Add(-time.Hour))
	writeTreeFile(t, filepath.Join(filepath.Dir(f.cgroupRoot), "cgroup.procs"), "250\n")
	f.setProc(t, 250, "Runner.Worker", time.Time{})
	c := newCollector(t, runnerHost("/system.slice/../.."), filepath.Join(t.TempDir(), "cursor.json"), &clock{now: t0})
	c.recognizers = []recognizer{f.recognizer()}
	sink := &recordingSink{}
	collect(t, c, sink)
	if got := runnerItem(t, sink).Attrs[AttrRunnerActivity]; got != RunnerUnknown {
		t.Fatalf("activity with a traversing ControlGroup = %q, want unknown", got)
	}
}

func TestCollectorLeavesOtherServicesUnrecognized(t *testing.T) {
	c := newCollector(t, host(), filepath.Join(t.TempDir(), "cursor.json"), &clock{now: t0})
	sink := &recordingSink{}
	collect(t, c, sink)
	inv, _ := sink.last(schema.InventorySystemdService)
	for _, it := range inv.Items {
		if _, ok := it.Attrs[AttrRecognizer]; ok {
			t.Fatalf("%s recognized: %v", it.ID, it.Attrs)
		}
	}
}
