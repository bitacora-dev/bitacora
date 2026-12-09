// bitacora-package-executor is a short-lived, root, systemd-path-triggered
// ADR-0022 helper. It maps two operation names to two fixed apt-get argv lists
// and, after a failed or timed-out update, runs two fixed read-only checks to
// report the package system's state. It never repairs, restarts or reboots.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/bitacora-dev/bitacora/internal/packageexecutor"
)

const (
	actionsFile = "/etc/bitacora/actions.json"

	// unitTimeout mirrors TimeoutStartSec= in
	// packaging/systemd/bitacora-package-executor.service. systemd kills the
	// helper at that point and no result would be written, so the helper
	// finishes its own work helperMargin earlier.
	unitTimeout  = 30 * time.Minute
	helperMargin = 2 * time.Minute

	// maxOperationTimeout leaves room inside the helper deadline for the two
	// read-only checks (checkTimeout each) and for writing the result.
	maxOperationTimeout = 25 * time.Minute
	checkTimeout        = time.Minute

	// terminateGrace is how long apt-get, dpkg and maintainer scripts get to
	// exit after SIGTERM before the whole process group is killed.
	terminateGrace = 30 * time.Second

	selfCgroupFile = "/proc/self/cgroup"
	cgroupRoot     = "/sys/fs/cgroup"
)

var errSharedCgroup = errors.New("not in the dedicated package executor service cgroup")

func main() {
	operationTimeout := flag.Duration("operation-timeout", maxOperationTimeout, "maximum duration of one package operation (at most 25m)")
	flag.Parse()
	if *operationTimeout <= 0 || *operationTimeout > maxOperationTimeout {
		fmt.Fprintf(os.Stderr, "bitacora-package-executor: -operation-timeout must be in (0, %s]\n", maxOperationTimeout)
		os.Exit(2)
	}
	allowlist, maxAge, err := loadConfig(actionsFile)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bitacora-package-executor:", err)
		os.Exit(1)
	}
	_, err = packageexecutor.ProcessAll(context.Background(), packageexecutor.Config{
		Allowlist:        allowlist,
		MaxCacheAge:      maxAge,
		OperationTimeout: *operationTimeout,
		Deadline:         time.Now().Add(unitTimeout - helperMargin),
		InspectState:     inspectState,
	}, run)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bitacora-package-executor:", err)
		os.Exit(1)
	}
}

func loadConfig(path string) (packageexecutor.Allowlist, time.Duration, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return packageexecutor.Allowlist{}, 0, fmt.Errorf("reading local action configuration: %w", err)
	}
	var config struct {
		RefreshPackageCache        bool `json:"refresh_package_cache"`
		ApplyPendingPackageUpdates bool `json:"apply_pending_package_updates"`
		PackageCacheMaxAgeSeconds  int  `json:"package_cache_max_age_seconds"`
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return packageexecutor.Allowlist{}, 0, fmt.Errorf("decoding local action configuration: %w", err)
	}
	maxAge := packageexecutor.DefaultMaxCacheAge
	if config.PackageCacheMaxAgeSeconds > 0 {
		maxAge = time.Duration(config.PackageCacheMaxAgeSeconds) * time.Second
	}
	return packageexecutor.Allowlist{RefreshPackageCache: config.RefreshPackageCache, ApplyPendingPackageUpdates: config.ApplyPendingPackageUpdates}, maxAge, nil
}

// nonInteractiveEnv is added to the unit's environment for every command.
// None of it comes from a request.
//   - DEBIAN_FRONTEND=noninteractive: debconf never waits for an answer.
//   - NEEDRESTART_MODE=l: needrestart's apt hook only lists services that use
//     outdated libraries. Without it, needrestart switches to automatic
//     restarts when it has no terminal, and this helper must never restart
//     services.
//   - APT_LISTCHANGES_FRONTEND=none: apt-listchanges, if installed, does not
//     page or ask for confirmation.
var nonInteractiveEnv = []string{
	"DEBIAN_FRONTEND=noninteractive",
	"NEEDRESTART_MODE=l",
	"APT_LISTCHANGES_FRONTEND=none",
}

// run is the only privileged mutating dispatch in this helper. No request
// data can change these argv values, paths, or package selection.
//
// The conffile policy is "keep the installed file": --force-confdef takes
// the package maintainer's default when the operator never touched the
// file, and --force-confold keeps an operator-modified file (dpkg leaves the
// new version next to it as *.dpkg-dist). dpkg therefore never prompts, and
// a remote, unattended upgrade never overwrites local configuration.
func run(ctx context.Context, operation packageexecutor.Operation) ([]byte, int, error) {
	switch operation {
	case packageexecutor.RefreshPackageCache:
		return execute(ctx, "/usr/bin/apt-get", "update")
	case packageexecutor.ApplyPendingPackageUpdates:
		return execute(ctx, "/usr/bin/apt-get", "-y",
			"-o", "Dpkg::Options::=--force-confdef",
			"-o", "Dpkg::Options::=--force-confold",
			"upgrade")
	default:
		return nil, 1, errors.New("operation is not executable")
	}
}

// inspectState runs the two fixed, read-only checks after a failed or timed
// out update. It reports; it never runs dpkg --configure -a or any repair.
func inspectState(ctx context.Context) string {
	var report bytes.Buffer
	for _, check := range [][]string{
		{"/usr/bin/dpkg", "--audit"},
		{"/usr/bin/apt-get", "check"},
	} {
		checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
		output, exitCode, err := execute(checkCtx, check[0], check[1:]...)
		cancel()
		fmt.Fprintf(&report, "$ %s %s\n", check[0], check[1])
		report.Write(output)
		if len(output) > 0 && output[len(output)-1] != '\n' {
			report.WriteByte('\n')
		}
		switch {
		case err != nil && exitCode < 0:
			fmt.Fprintf(&report, "(could not complete: %v)\n", err)
		case exitCode == 0 && len(output) == 0:
			fmt.Fprintf(&report, "(exit 0, nothing reported)\n")
		default:
			fmt.Fprintf(&report, "(exit %d)\n", exitCode)
		}
	}
	return report.String()
}

// execute runs one fixed command in its own process group with stdin on
// /dev/null. When ctx ends, the child process group gets SIGTERM, then
// SIGKILL after terminateGrace. Processes in other groups are stopped only
// when the helper runs in its dedicated service cgroup.
func execute(ctx context.Context, path string, args ...string) ([]byte, int, error) {
	command := exec.CommandContext(ctx, path, args...)
	command.Env = append(os.Environ(), nonInteractiveEnv...)
	command.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	command.Cancel = func() error {
		return syscall.Kill(-command.Process.Pid, syscall.SIGTERM)
	}
	command.WaitDelay = terminateGrace
	var output bytes.Buffer
	command.Stdout = &output
	command.Stderr = &output
	err := command.Run()
	if ctx.Err() != nil && command.Process != nil {
		// Whatever survived SIGTERM in the group does not outlive the report.
		_ = syscall.Kill(-command.Process.Pid, syscall.SIGKILL)
		// apt-get starts dpkg in a process group of its own, so dpkg and the
		// maintainer script it runs are still alive, holding the dpkg lock.
		// Stop everything else in this unit's cgroup — what systemd would do
		// when the unit ends — so the state checks see the package system at
		// rest rather than a lock held by a process about to be killed.
		output.WriteString(stopUnitProcesses())
	}
	if err == nil {
		return output.Bytes(), 0, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return output.Bytes(), exitErr.ExitCode(), err
	}
	return output.Bytes(), -1, err
}

// stopUnitProcesses sends SIGTERM, then SIGKILL after terminateGrace, to
// every other process in the helper's own cgroup and waits for them to exit.
// The helper is the unit's only long-lived process, so after an operation
// has been ended these can only be what that operation started. It returns a
// line for the job output describing what it did, or nothing.
func stopUnitProcesses() string {
	pids, err := unitProcesses(selfCgroupFile, cgroupRoot, os.Getpid())
	if err != nil {
		return fmt.Sprintf("bitacora-package-executor: only the child process group was signaled; cgroup-wide termination skipped, other operation processes may remain: %v\n", err)
	}
	if len(pids) == 0 {
		return ""
	}
	stopped := len(pids)
	for _, step := range []struct {
		signal syscall.Signal
		wait   time.Duration
	}{{syscall.SIGTERM, terminateGrace}, {syscall.SIGKILL, 5 * time.Second}} {
		for _, pid := range pids {
			_ = syscall.Kill(pid, step.signal)
		}
		deadline := time.Now().Add(step.wait)
		for len(pids) > 0 && time.Now().Before(deadline) {
			time.Sleep(200 * time.Millisecond)
			if pids, err = unitProcesses(selfCgroupFile, cgroupRoot, os.Getpid()); err != nil {
				return fmt.Sprintf("bitacora-package-executor: could not list the operation's remaining processes: %v\n", err)
			}
		}
		if len(pids) == 0 {
			return fmt.Sprintf("bitacora-package-executor: stopped %d remaining process(es) of the operation (dpkg runs outside apt-get's process group)\n", stopped)
		}
	}
	return fmt.Sprintf("bitacora-package-executor: %d process(es) of the operation did not exit after SIGKILL: %v\n", len(pids), pids)
}

// unitProcesses returns the processes in the cgroup v2 group named by
// selfCgroup (normally /proc/self/cgroup), under root, other than self.
func unitProcesses(selfCgroup, root string, self int) ([]int, error) {
	data, err := os.ReadFile(selfCgroup)
	if err != nil {
		return nil, err
	}
	group, found := "", false
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if rest, ok := strings.CutPrefix(line, "0::"); ok {
			group, found = rest, true
		}
	}
	if !found {
		return nil, errors.New("not on the unified cgroup v2 hierarchy")
	}
	if !filepath.IsAbs(group) || filepath.Clean(group) != group || filepath.Base(group) != "bitacora-package-executor.service" {
		return nil, errSharedCgroup
	}
	procs, err := os.ReadFile(filepath.Join(root, filepath.Clean("/"+group), "cgroup.procs"))
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, field := range strings.Fields(string(procs)) {
		pid, err := strconv.Atoi(field)
		if err != nil {
			return nil, fmt.Errorf("parsing cgroup.procs: %w", err)
		}
		if pid != self {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}
