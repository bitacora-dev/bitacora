// SPDX-License-Identifier: Apache-2.0

package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestAgentKitStagesUseAMD64(t *testing.T) {
	data, err := os.ReadFile("../../Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"gotoolchain", "agentkit"} {
		re := regexp.MustCompile(`(?m)^FROM --platform=linux/amd64 \S+ AS ` + stage + `$`)
		if !re.Match(data) {
			t.Errorf("%s must use linux/amd64, including its Go toolchain", stage)
		}
	}
}

// goBuildReached is what the stub go prints: seeing it means the script got
// past every precondition check.
const goBuildReached = "stub go reached"

// kitBuildPath returns a PATH that holds only stubs and the few host
// utilities build-agent-kit.sh needs before it calls go, so the outcome does
// not depend on which compilers or tools the test host has. Every tool the
// script checks for is a stub; compilers maps a command name to the target it
// reports for -dumpmachine.
func kitBuildPath(t *testing.T, compilers map[string]string, missing ...string) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	write("go", "echo '"+goBuildReached+"' >&2\nexit 1\n")
	for _, tool := range []string{"objdump", "tar", "gzip", "sha256sum"} {
		if slices.Contains(missing, tool) {
			continue
		}
		write(tool, "echo 'unexpected "+tool+"' >&2\nexit 1\n")
	}
	for name, target := range compilers {
		write(name, "echo '"+target+"'\n")
	}
	for _, util := range []string{"mkdir", "mktemp", "rm"} {
		p, err := exec.LookPath(util)
		if err != nil {
			t.Fatalf("host utility %s: %v", util, err)
		}
		if err := os.Symlink(p, filepath.Join(dir, util)); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func runKitBuild(t *testing.T, path, cc string) (string, error) {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}
	cmd := exec.Command(bash, "build-agent-kit.sh", "../..", filepath.Join(t.TempDir(), "out"), "unknown")
	cmd.Env = []string{"PATH=" + path, "HOME=" + t.TempDir(), "CC=" + cc}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestKitBuildRejectsNonAMD64Compiler(t *testing.T) {
	want := "build-agent-kit: compiler must target linux/amd64 (got aarch64-linux-gnu); " +
		"use the Docker agentkit stage or set CC to an amd64 cross compiler with matching libsystemd and glibc 2.28\n"
	for name, missing := range map[string][]string{
		"all tools present": nil,
		// The compiler target is checked first, so a native arm64 host
		// gets this message even when it also lacks other tools.
		"tools missing": {"objdump", "sha256sum"},
	} {
		t.Run(name, func(t *testing.T) {
			path := kitBuildPath(t, map[string]string{"gcc": "aarch64-linux-gnu"}, missing...)
			out, err := runKitBuild(t, path, "gcc")
			if err == nil || out != want {
				t.Fatalf("got %v:\n%q\nwant:\n%q", err, out, want)
			}
		})
	}
}

func TestKitBuildAcceptsCrossCompilerWithoutGCC(t *testing.T) {
	path := kitBuildPath(t, map[string]string{"x86_64-linux-gnu-gcc": "x86_64-linux-gnu"})
	out, err := runKitBuild(t, path, "x86_64-linux-gnu-gcc")
	if err == nil || strings.Contains(out, "build-agent-kit:") || !strings.Contains(out, goBuildReached) {
		t.Fatalf("expected the checks to pass and the build to reach go, got %v:\n%s", err, out)
	}
}

func TestKitBuildRejectsBlankCC(t *testing.T) {
	path := kitBuildPath(t, map[string]string{"gcc": "x86_64-linux-gnu"})
	out, err := runKitBuild(t, path, " \t ")
	want := "build-agent-kit: CC is set but names no compiler\n"
	if err == nil || out != want {
		t.Fatalf("got %v:\n%q\nwant:\n%q", err, out, want)
	}
}
