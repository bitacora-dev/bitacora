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
)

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
// /dev/null. When ctx ends, the whole group (apt-get, dpkg and any
// maintainer script) gets SIGTERM, then SIGKILL after terminateGrace, so a
// timed-out upgrade stops at a definite point that dpkg --audit can describe.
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
