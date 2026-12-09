package systemd

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// A recognizer adds meaning to a known family of service units (ADR-0031,
// "Servicios y ejecutores de GitHub Actions"): it matches units by name and
// enriches their inventory item with attributes the generic service
// properties do not carry. Recognizers only read files; they never run a
// command (ADR-0012) and never act on what they observe.
type recognizer interface {
	// match reports whether a service unit belongs to the family.
	match(unit string) bool
	// observe returns the attributes to add to the unit's inventory item
	// this cycle. prev is the state observe returned for the same unit last
	// cycle (nil the first time); the state it returns is carried to the
	// next one.
	observe(unit string, st *unitState, prev any, now time.Time) (schema.Labels, any)
}

// recognize runs the first matching recognizer over every service of this
// cycle. A service no recognizer matches carries no extra attributes.
func (c *Collector) recognize(services []Unit, states map[string]*unitState, now time.Time) {
	for _, u := range services {
		st := states[u.Name]
		if st == nil {
			continue
		}
		st.recognized = nil
		for _, r := range c.recognizers {
			if !r.match(u.Name) {
				continue
			}
			st.recognized, st.recognizerState = r.observe(u.Name, st, st.recognizerState, now)
			break
		}
		if st.recognized == nil {
			st.recognizerState = nil
		}
	}
}

// Inventory attributes a recognized GitHub Actions runner service carries,
// besides every ordinary service attribute.
const (
	AttrRecognizer      = "recognizer"
	AttrRunnerID        = "runner_id"
	AttrRunnerScope     = "runner_scope"
	AttrRunnerName      = "runner_name"
	AttrRunnerActivity  = "runner_activity"
	AttrRunnerBusySince = "runner_busy_since"

	// RecognizerGitHubActionsRunner is the value of AttrRecognizer for a
	// self-hosted GitHub Actions runner service.
	RecognizerGitHubActionsRunner = "github_actions_runner"

	// Values of AttrRunnerActivity. It is only reported while the service is
	// up; a runner whose service is down has no activity at all.
	RunnerIdle    = "idle"
	RunnerBusy    = "busy"
	RunnerUnknown = "unknown"
)

const (
	runnerUnitPrefix = "actions.runner."
	runnerUnitSuffix = ".service"

	// runnerWorkerComm is the comm of the process the runner's listener
	// spawns for the duration of one job, and only then.
	runnerWorkerComm = "Runner.Worker"

	// DefaultCgroupRoot and DefaultProcRoot are where the cgroup v2
	// hierarchy and procfs are mounted.
	DefaultCgroupRoot = "/sys/fs/cgroup"
	DefaultProcRoot   = "/proc"

	// userHZ is the unit of /proc/<pid>/stat's starttime. The kernel
	// exports it as USER_HZ, which is 100 on every architecture Linux
	// supports today; reading sysconf(_SC_CLK_TCK) would need CGO.
	userHZ = 100

	// Read bounds, so a pathological cgroup or a hostile process name
	// cannot make one cycle arbitrarily expensive (ADR-0024).
	maxCgroupProcsBytes = 256 << 10
	maxCgroupPIDs       = 8192
	maxProcFileBytes    = 4 << 10
)

// errRunnerUnreadable marks every reason the busy state could not be
// established. The runner is then reported unknown, never guessed.
var errRunnerUnreadable = errors.New("runner cgroup unreadable")

// runnerIdentity is what the name of a runner service tells about the runner.
type runnerIdentity struct {
	// id is the raw part of the unit name between "actions.runner." and
	// ".service": the runner's stable identity, always known.
	id string
	// scope and name are only set when id splits unambiguously into
	// "<scope>.<name>"; both are empty ("not determined") otherwise.
	scope, name string
}

const (
	// The installer's limits on Linux (actions/runner,
	// src/Runner.Listener/Configuration/ServiceControlManager.cs): a
	// service name longer than runnerMaxUnitLen is shortened, the scope to
	// runnerMaxScopeLen characters and the runner name as needed, and a
	// random "-NNNN" is appended to the name.
	runnerMaxUnitLen  = 150
	runnerMaxScopeLen = 70
)

// parseRunnerUnit parses actions.runner.<scope>.<name>.service.
//
// The installer (actions/runner,
// src/Runner.Listener/Configuration/ServiceControlManager.cs,
// CalculateServiceName) builds the scope from "<owner>/<repo>" (or "<org>")
// by replacing every character outside [0-9a-zA-Z._-] with "-": dots,
// underscores and dashes of the owner and the repository are kept. The runner
// name is not sanitised at all (the service script only turns spaces into
// "_"). So the boundary is only certain when the middle part holds exactly one
// dot; with more, "acme-my.repo.build-01" may be scope "acme-my.repo" or
// scope "acme-my" with name "repo.build-01", and neither the unit name nor its
// Description ("GitHub Actions Runner (<scope>.<name>)", same file) can tell.
// Scope and name are then left undetermined, never guessed. They are also left
// undetermined when the installer may have shortened the name: both would be
// truncated forms, not the real values. The scope is never split on "-":
// owners and repositories may both contain dashes.
func parseRunnerUnit(unit string) (runnerIdentity, bool) {
	if !strings.HasPrefix(unit, runnerUnitPrefix) || !strings.HasSuffix(unit, runnerUnitSuffix) {
		return runnerIdentity{}, false
	}
	middle := unit[len(runnerUnitPrefix) : len(unit)-len(runnerUnitSuffix)]
	if strings.Contains(middle, "@") {
		return runnerIdentity{}, false // a template or template instance, not an installed runner
	}
	// The installer always joins scope and name with a dot, around two
	// non-empty parts.
	if !strings.Contains(middle, ".") || strings.HasPrefix(middle, ".") || strings.HasSuffix(middle, ".") {
		return runnerIdentity{}, false
	}
	r := runnerIdentity{id: middle}
	if strings.Count(middle, ".") != 1 || runnerNameMayBeShortened(unit, middle) {
		return r, true
	}
	r.scope, r.name, _ = strings.Cut(middle, ".")
	return r, true
}

// runnerNameMayBeShortened reports whether the installer may have shortened
// this unit name: it ends with the random "-NNNN" suffix and either has the
// maximum length (the runner name was cut) or a dot right after
// runnerMaxScopeLen characters (only the scope was cut). A genuine name that
// happens to look like that only loses its split, never gets a wrong one.
func runnerNameMayBeShortened(unit, middle string) bool {
	n := len(middle)
	if n < 5 || middle[n-5] != '-' {
		return false
	}
	for _, c := range middle[n-4:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return len(unit) == runnerMaxUnitLen || (n > runnerMaxScopeLen && middle[runnerMaxScopeLen] == '.')
}

// runnerRecognizer recognizes self-hosted GitHub Actions runners installed
// as services and tells whether each one is running a job.
type runnerRecognizer struct {
	cgroupRoot string
	procRoot   string
	// readFile reads a /proc or cgroup file of at most limit bytes; nil
	// means readBounded. Tests inject errors no real file can reproduce.
	readFile func(path string, limit int64) ([]byte, error)
}

// runnerState is what is remembered about one runner between cycles: the
// Runner.Worker PID last seen and since when it has been busy.
type runnerState struct {
	workerPID int
	since     time.Time
}

func (r runnerRecognizer) match(unit string) bool {
	_, ok := parseRunnerUnit(unit)
	return ok
}

func (r runnerRecognizer) read(path string, limit int64) ([]byte, error) {
	if r.readFile != nil {
		return r.readFile(path, limit)
	}
	return readBounded(path, limit)
}

func (r runnerRecognizer) observe(unit string, st *unitState, prev any, now time.Time) (schema.Labels, any) {
	ru, ok := parseRunnerUnit(unit)
	if !ok {
		return nil, nil
	}
	attrs := schema.Labels{
		AttrRecognizer: RecognizerGitHubActionsRunner,
		AttrRunnerID:   truncate(ru.id, maxDescriptionLen),
	}
	if ru.scope != "" {
		attrs[AttrRunnerScope] = truncate(ru.scope, maxDescriptionLen)
		attrs[AttrRunnerName] = truncate(ru.name, maxDescriptionLen)
	}
	if !UnitUp(st.row.ActiveState) {
		return attrs, nil // down: no activity, and a later job starts a fresh busy period
	}
	last, _ := prev.(runnerState)
	pid, err := r.findWorker(st.service.ControlGroup, last.workerPID)
	if err != nil {
		// Keep what was known: if the same worker is seen again next
		// cycle, its busy period has not been interrupted.
		attrs[AttrRunnerActivity] = RunnerUnknown
		return attrs, last
	}
	if pid == 0 {
		attrs[AttrRunnerActivity] = RunnerIdle
		return attrs, nil
	}
	next := last
	if pid != last.workerPID || last.since.IsZero() {
		next = runnerState{workerPID: pid, since: now}
		if started, err := r.processStart(pid); err == nil && !started.After(now) {
			next.since = started
		}
	}
	attrs[AttrRunnerActivity] = RunnerBusy
	attrs[AttrRunnerBusySince] = next.since.UTC().Format(time.RFC3339)
	return attrs, next
}

// UnitUp reports whether a unit's ActiveState means its processes are (or are
// about to be) running.
func UnitUp(activeState string) bool {
	switch activeState {
	case "active", "activating", "reloading", "refreshing":
		return true
	}
	return false
}

// findWorker returns the PID of a Runner.Worker in the unit's cgroup, or 0
// when there is none. prefer, the worker seen last cycle, is checked first so
// a busy runner costs one comm read per cycle, however many processes its job
// spawned; otherwise PIDs are scanned in ascending order, which finds the
// worker before the job processes it spawned. A PID that exited between
// reading cgroup.procs and its comm (ENOENT, or ESRCH from a read of a
// process that is being reaped) is skipped; a cgroup whose processes are all
// unreadable (procfs mounted with hidepid, say) is an error, not an idle
// runner.
func (r runnerRecognizer) findWorker(controlGroup string, prefer int) (int, error) {
	dir, err := cgroupDir(r.cgroupRoot, controlGroup)
	if err != nil {
		return 0, err
	}
	data, err := r.read(filepath.Join(dir, "cgroup.procs"), maxCgroupProcsBytes)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", errRunnerUnreadable, err)
	}
	pids, err := parsePIDs(data)
	if err != nil {
		return 0, err
	}
	if prefer > 0 {
		for _, pid := range pids {
			if pid != prefer {
				continue
			}
			if comm, err := r.comm(pid); err == nil && comm == runnerWorkerComm {
				return pid, nil
			}
			break
		}
	}
	if len(pids) > maxCgroupPIDs {
		return 0, fmt.Errorf("%w: more than %d processes", errRunnerUnreadable, maxCgroupPIDs)
	}
	sort.Ints(pids)
	readable := 0
	for _, pid := range pids {
		comm, err := r.comm(pid)
		if processGone(err) {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("%w: %v", errRunnerUnreadable, err)
		}
		readable++
		if comm == runnerWorkerComm {
			return pid, nil
		}
	}
	if len(pids) > 0 && readable == 0 {
		return 0, fmt.Errorf("%w: no process of %s is readable", errRunnerUnreadable, controlGroup)
	}
	return 0, nil
}

// processGone reports whether reading a /proc/<pid> file failed because the
// process no longer exists: its directory is gone (ENOENT), or the open
// succeeded and the read raced with the exit (ESRCH). Any other error, EACCES
// among them, means the process could not be read, not that it is absent.
func processGone(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

// cgroupDir validates a unit's ControlGroup before joining it under root:
// it must be an absolute cgroup path below the root cgroup, made only of
// non-empty components other than "." and "..". Anything else — empty (the
// service is not running or its properties were never read), "/" (the whole
// host), a relative path, traversal, NUL — is rejected instead of cleaned.
func cgroupDir(root, controlGroup string) (string, error) {
	if controlGroup == "" {
		return "", fmt.Errorf("%w: no control group", errRunnerUnreadable)
	}
	if len(controlGroup) > maxPathLen || !strings.HasPrefix(controlGroup, "/") || strings.ContainsRune(controlGroup, 0) {
		return "", fmt.Errorf("%w: malformed control group %q", errRunnerUnreadable, controlGroup)
	}
	rel := controlGroup[1:]
	if rel == "" {
		return "", fmt.Errorf("%w: control group is the root cgroup", errRunnerUnreadable)
	}
	for _, part := range strings.Split(rel, "/") {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("%w: malformed control group %q", errRunnerUnreadable, controlGroup)
		}
	}
	return filepath.Join(root, filepath.FromSlash(rel)), nil
}

// parsePIDs reads cgroup.procs: one positive decimal PID per line. The
// number of PIDs is bounded by maxCgroupProcsBytes; findWorker applies
// maxCgroupPIDs after it has checked the worker it already knows.
func parsePIDs(data []byte) ([]int, error) {
	var pids []int
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		pid, err := strconv.Atoi(line)
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("%w: malformed cgroup.procs line %q", errRunnerUnreadable, line)
		}
		pids = append(pids, pid)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("%w: %v", errRunnerUnreadable, err)
	}
	return pids, nil
}

func (r runnerRecognizer) comm(pid int) (string, error) {
	data, err := r.read(filepath.Join(r.procRoot, strconv.Itoa(pid), "comm"), maxProcFileBytes)
	if err != nil {
		return "", err
	}
	return strings.TrimRight(string(data), "\n"), nil
}

// processStart is when a process started: /proc/<pid>/stat's starttime
// (clock ticks after boot, field 22) plus /proc/stat's btime.
func (r runnerRecognizer) processStart(pid int) (time.Time, error) {
	stat, err := readBounded(filepath.Join(r.procRoot, strconv.Itoa(pid), "stat"), maxProcFileBytes)
	if err != nil {
		return time.Time{}, err
	}
	// comm, field 2, is parenthesised and may itself contain spaces and
	// parentheses: the fields resume after the last ')'.
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return time.Time{}, errors.New("malformed /proc stat")
	}
	fields := strings.Fields(string(stat[end+1:]))
	const startTimeField = 22 - 3 // fields[0] is field 3 (state)
	if len(fields) <= startTimeField {
		return time.Time{}, errors.New("short /proc stat")
	}
	ticks, err := strconv.ParseUint(fields[startTimeField], 10, 63)
	if err != nil {
		return time.Time{}, fmt.Errorf("malformed starttime: %w", err)
	}
	boot, err := r.bootTime()
	if err != nil {
		return time.Time{}, err
	}
	return boot.Add(time.Duration(ticks) * (time.Second / userHZ)), nil
}

func (r runnerRecognizer) bootTime() (time.Time, error) {
	f, err := os.Open(filepath.Join(r.procRoot, "stat"))
	if err != nil {
		return time.Time{}, err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if v, ok := strings.CutPrefix(sc.Text(), "btime "); ok {
			secs, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
			if err != nil || secs <= 0 {
				return time.Time{}, errors.New("malformed btime")
			}
			return time.Unix(secs, 0).UTC(), nil
		}
	}
	if err := sc.Err(); err != nil {
		return time.Time{}, err
	}
	return time.Time{}, errors.New("no btime in /proc/stat")
}

// readBounded reads at most limit bytes of a file; a larger file is an
// error rather than a silently truncated read.
func readBounded(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, limit)
	}
	return data, nil
}
