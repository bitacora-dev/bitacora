// SPDX-License-Identifier: Apache-2.0

package docker

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// These tests run hub-entrypoint.sh without Docker and without root. The
// identity and directories it hardcodes are rewritten in a temporary copy so
// that "the owner is right" and "the owner is wrong" can both be produced by
// an unprivileged user, and id, chown and su-exec are stubs on PATH that
// record what the script would have done.

type entrypointRun struct {
	stdout, stderr string
	chown          []string // one entry per chown invocation: its arguments
	dropped        []string // su-exec arguments, nil when the script never dropped privileges
	execed         []string // arguments of the hub when started unprivileged
	exitErr        error
}

type entrypointOptions struct {
	fakeUID    string // what the stub id -u prints
	dataUID    int
	dataGID    int
	dirs       []string
	chownFails bool
	noSuExec   bool
	suExecFail bool
	noArgs     bool
}

func runEntrypoint(t *testing.T, opts entrypointOptions) entrypointRun {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	original, err := os.ReadFile("hub-entrypoint.sh")
	if err != nil {
		t.Fatal(err)
	}
	script := string(original)
	for old, new := range map[string]string{
		"DATA_UID=10001": `DATA_UID=` + fmt.Sprint(opts.dataUID),
		"DATA_GID=10001": `DATA_GID=` + fmt.Sprint(opts.dataGID),
		`DATA_DIRS="/var/lib/bitacora /etc/bitacora"`: `DATA_DIRS="` + strings.Join(opts.dirs, " ") + `"`,
	} {
		if !strings.Contains(script, old) {
			t.Fatalf("hub-entrypoint.sh no longer contains %q; update this test", old)
		}
		script = strings.Replace(script, old, new, 1)
	}

	work := t.TempDir()
	bin := filepath.Join(work, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(work, "stub.log")
	stub := func(name, body string) {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stub("id", `echo "$FAKE_UID"`+"\n")
	if opts.chownFails {
		stub("chown", `echo "chown: $*: Read-only file system" >&2; exit 1`+"\n")
	} else {
		stub("chown", `echo "CHOWN $*" >>"$STUB_LOG"`+"\n")
	}
	if !opts.noSuExec {
		body := `echo "SUEXEC $*" >>"$STUB_LOG"` + "\n"
		if opts.suExecFail {
			body = `echo "su-exec: setgroups: Operation not permitted" >&2; exit 1` + "\n"
		}
		stub("su-exec", body)
	}
	stub("hub", `echo "HUB $*" >>"$STUB_LOG"`+"\n")

	scriptPath := filepath.Join(work, "entrypoint.sh")
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	args := []string{scriptPath, filepath.Join(bin, "hub"), "-addr=0.0.0.0:8081"}
	if opts.noArgs {
		args = args[:1]
	}
	cmd := exec.Command("sh", args...)
	cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "FAKE_UID="+opts.fakeUID, "STUB_LOG="+log)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	run := entrypointRun{exitErr: cmd.Run(), stdout: stdout.String(), stderr: stderr.String()}
	data, _ := os.ReadFile(log)
	for _, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		switch {
		case strings.HasPrefix(line, "CHOWN "):
			run.chown = append(run.chown, strings.TrimPrefix(line, "CHOWN "))
		case strings.HasPrefix(line, "SUEXEC "):
			run.dropped = strings.Fields(strings.TrimPrefix(line, "SUEXEC "))
		case strings.HasPrefix(line, "HUB "):
			run.execed = strings.Fields(strings.TrimPrefix(line, "HUB "))
		}
	}
	return run
}

func ownIDs() (int, int) { return os.Getuid(), os.Getgid() }

func TestEntrypointDropsPrivilegesToTheFixedAccountWhenStartedAsRoot(t *testing.T) {
	uid, gid := ownIDs()
	dir := t.TempDir()
	run := runEntrypoint(t, entrypointOptions{fakeUID: "0", dataUID: uid, dataGID: gid, dirs: []string{dir}})
	if run.exitErr != nil {
		t.Fatalf("entrypoint failed: %v\n%s", run.exitErr, run.stderr)
	}
	want := fmt.Sprintf("%d:%d /", uid, gid)
	if len(run.dropped) < 3 || run.dropped[0] != fmt.Sprintf("%d:%d", uid, gid) || !strings.HasSuffix(run.dropped[1], "/hub") || run.dropped[2] != "-addr=0.0.0.0:8081" {
		t.Fatalf("su-exec arguments = %v, want %s<hub> -addr=0.0.0.0:8081", run.dropped, want)
	}
	if run.execed != nil {
		t.Fatalf("the hub must be started through su-exec, but ran directly: %v", run.execed)
	}
}

func TestEntrypointDoesNotChownWhenOwnershipIsAlreadyRight(t *testing.T) {
	uid, gid := ownIDs()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "metrics", "raw"), 0o700); err != nil {
		t.Fatal(err)
	}
	run := runEntrypoint(t, entrypointOptions{fakeUID: "0", dataUID: uid, dataGID: gid, dirs: []string{dir}})
	if run.exitErr != nil {
		t.Fatalf("entrypoint failed: %v\n%s", run.exitErr, run.stderr)
	}
	if len(run.chown) != 0 {
		t.Fatalf("chown ran on a correctly owned volume: %v", run.chown)
	}
	if run.dropped == nil {
		t.Fatal("privileges were not dropped")
	}
}

func TestEntrypointChownsAWrongOwnerWithoutDereferencing(t *testing.T) {
	uid, gid := ownIDs()
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "shadow")
	if err := os.WriteFile(outside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "planted")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Dir(outside), filepath.Join(dir, "planted-dir")); err != nil {
		t.Fatal(err)
	}
	// dataUID differs from every file's owner: all entries need a fix.
	run := runEntrypoint(t, entrypointOptions{fakeUID: "0", dataUID: uid + 1, dataGID: gid, dirs: []string{dir}})
	if run.exitErr != nil {
		t.Fatalf("entrypoint failed: %v\n%s", run.exitErr, run.stderr)
	}
	if len(run.chown) == 0 {
		t.Fatal("expected chown to run")
	}
	for _, call := range run.chown {
		if !strings.HasPrefix(call, fmt.Sprintf("-h %d:%d ", uid+1, gid)) {
			t.Errorf("chown must use -h (no dereference) and the fixed owner, got %q", call)
		}
		if strings.Contains(call, outside) || strings.Contains(call, filepath.Dir(outside)+" ") {
			t.Errorf("chown reached outside the volume: %q", call)
		}
	}
	all := strings.Join(run.chown, "\n")
	if !strings.Contains(all, filepath.Join(dir, "planted")) {
		t.Errorf("the planted link itself should be re-owned (-h), chown calls: %s", all)
	}
}

func TestEntrypointFinishesAPartiallyMigratedTree(t *testing.T) {
	uid, gid := ownIDs()
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	other := -1
	for _, g := range groups {
		if g != gid {
			other = g
			break
		}
	}
	if other < 0 {
		t.Skip("needs a secondary group to fake a foreign owner without root")
	}
	dir := t.TempDir()
	deep := filepath.Join(dir, "metrics", "raw", "2026")
	if err := os.MkdirAll(deep, 0o700); err != nil {
		t.Fatal(err)
	}
	straggler := filepath.Join(deep, "segment.dat")
	if err := os.WriteFile(straggler, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// BSD-derived systems give new directories their parent's group: pin the
	// whole tree to our own group first, then break one entry.
	for _, p := range []string{dir, filepath.Join(dir, "metrics"), filepath.Join(dir, "metrics", "raw"), deep} {
		if err := os.Chown(p, uid, gid); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chown(straggler, -1, other); err != nil {
		t.Fatal(err)
	}
	// The top-level directory is already right; only a deep entry is not.
	run := runEntrypoint(t, entrypointOptions{fakeUID: "0", dataUID: uid, dataGID: gid, dirs: []string{dir}})
	if run.exitErr != nil {
		t.Fatalf("entrypoint failed: %v\n%s", run.exitErr, run.stderr)
	}
	// The stub cannot really change owners, so the script's diagnostic probe
	// (a second chown on the directory itself, run because the tree still
	// looks wrong) is expected; only the first call is the migration.
	all := run.chown[0]
	if !strings.Contains(all, straggler) {
		t.Fatalf("the straggler must be re-owned although the top level is right; chown calls: %q", all)
	}
	if regexp.MustCompile(` ` + regexp.QuoteMeta(dir) + `(\s|$)`).MatchString(all) {
		t.Errorf("only mismatching entries may be touched, the correctly owned top level was chowned too: %q", all)
	}
}

func TestEntrypointSkipsASymlinkedDataDirectory(t *testing.T) {
	uid, gid := ownIDs()
	target := t.TempDir()
	link := filepath.Join(t.TempDir(), "volume")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	run := runEntrypoint(t, entrypointOptions{fakeUID: "0", dataUID: uid + 1, dataGID: gid, dirs: []string{link}})
	if run.exitErr != nil {
		t.Fatalf("entrypoint failed: %v\n%s", run.exitErr, run.stderr)
	}
	if len(run.chown) != 0 {
		t.Fatalf("a symlinked data directory must be left alone, chown ran: %v", run.chown)
	}
	if !strings.Contains(run.stderr, "symbolic link") {
		t.Errorf("expected a message about the symlink, got %q", run.stderr)
	}
}

func TestEntrypointToleratesAReadOnlyVolume(t *testing.T) {
	uid, gid := ownIDs()
	dir := t.TempDir()
	run := runEntrypoint(t, entrypointOptions{fakeUID: "0", dataUID: uid + 1, dataGID: gid, dirs: []string{dir}, chownFails: true})
	if run.exitErr != nil {
		t.Fatalf("a failing chown must not crash the container: %v\n%s", run.exitErr, run.stderr)
	}
	if run.dropped == nil {
		t.Fatal("the hub must still be started (it checks access itself)")
	}
	for _, want := range []string{"WARNING", "read-only", "chown -R"} {
		if !strings.Contains(run.stderr, want) {
			t.Errorf("stderr should contain %q, got %q", want, run.stderr)
		}
	}
}

func TestEntrypointDoesNothingWhenAlreadyUnprivileged(t *testing.T) {
	uid, gid := ownIDs()
	dir := t.TempDir()
	run := runEntrypoint(t, entrypointOptions{fakeUID: "10001", dataUID: uid + 1, dataGID: gid, dirs: []string{dir}})
	if run.exitErr != nil {
		t.Fatalf("entrypoint failed: %v\n%s", run.exitErr, run.stderr)
	}
	if len(run.chown) != 0 || run.dropped != nil {
		t.Fatalf("unprivileged start must neither chown nor drop: chown=%v su-exec=%v", run.chown, run.dropped)
	}
	if len(run.execed) != 1 || run.execed[0] != "-addr=0.0.0.0:8081" {
		t.Fatalf("the hub must be exec'd directly with its arguments, got %v", run.execed)
	}
}

func TestEntrypointRefusesToRunAsRootWithoutSuExec(t *testing.T) {
	uid, gid := ownIDs()
	dir := t.TempDir()
	run := runEntrypoint(t, entrypointOptions{fakeUID: "0", dataUID: uid, dataGID: gid, dirs: []string{dir}, noSuExec: true})
	if run.exitErr == nil {
		t.Fatal("must fail closed instead of running the hub as root")
	}
	if run.execed != nil {
		t.Fatalf("the hub ran as root: %v", run.execed)
	}
}

func TestEntrypointExplainsAFailedPrivilegeDrop(t *testing.T) {
	uid, gid := ownIDs()
	dir := t.TempDir()
	run := runEntrypoint(t, entrypointOptions{fakeUID: "0", dataUID: uid + 1, dataGID: gid, dirs: []string{dir}, suExecFail: true})
	if run.exitErr == nil {
		t.Fatal("a failed privilege drop must exit non-zero")
	}
	if run.execed != nil || run.dropped != nil {
		t.Fatalf("the hub must never run: hub=%v su-exec=%v", run.execed, run.dropped)
	}
	if len(run.chown) != 0 {
		t.Fatalf("nothing may be changed when the drop is impossible: %v", run.chown)
	}
	for _, want := range []string{"CHOWN", "SETUID", "SETGID", fmt.Sprintf("--user %d:%d", uid+1, gid), "cap_drop"} {
		if !strings.Contains(run.stderr, want) {
			t.Errorf("stderr should mention %q, got %q", want, run.stderr)
		}
	}
}

func TestEntrypointWithoutArgumentsPrintsUsageInBothBranches(t *testing.T) {
	uid, gid := ownIDs()
	for _, fakeUID := range []string{"0", "10001"} {
		run := runEntrypoint(t, entrypointOptions{fakeUID: fakeUID, dataUID: uid, dataGID: gid, dirs: []string{t.TempDir()}, noArgs: true})
		if run.exitErr == nil {
			t.Errorf("uid %s: no command must fail instead of exiting 0", fakeUID)
		}
		if !strings.Contains(run.stderr, "usage") {
			t.Errorf("uid %s: expected a usage message, got %q", fakeUID, run.stderr)
		}
		if run.chown != nil || run.dropped != nil || run.execed != nil {
			t.Errorf("uid %s: nothing may run without a command", fakeUID)
		}
	}
}
