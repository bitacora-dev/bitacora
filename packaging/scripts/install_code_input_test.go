// SPDX-License-Identifier: Apache-2.0

package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// runInstaller runs install.sh with arguments that must stop in argument
// handling, before anything is checked or changed on the machine.
func runInstaller(t *testing.T, env []string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{"install.sh"}, args...)...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, env...)
	out, err := cmd.CombinedOutput()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), code
}

const goodHub = "https://hub.example.com"

func TestInstallerCodeFileIsReadAndValidated(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad")
	if err := os.WriteFile(bad, []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, status := runInstaller(t, nil, "--hub", goodHub, "--code-file", bad)
	if status == 0 || !strings.Contains(out, "enrollment code is malformed") {
		t.Fatalf("a malformed code in --code-file must be rejected as malformed, got %d: %s", status, out)
	}
	if strings.Contains(out, "short") {
		t.Fatalf("the code must never be echoed: %s", out)
	}

	out, status = runInstaller(t, nil, "--hub", goodHub, "--code-file", filepath.Join(dir, "missing"))
	if status == 0 || !strings.Contains(out, "--code-file") || strings.Contains(out, "unknown argument") {
		t.Fatalf("a missing --code-file must be reported as such, got %d: %s", status, out)
	}
}

func TestInstallerCodeFromEnvironmentIsValidated(t *testing.T) {
	out, status := runInstaller(t, []string{"BITACORA_ENROLL_CODE=tooshort"}, "--hub", goodHub)
	if status == 0 || !strings.Contains(out, "enrollment code is malformed") {
		t.Fatalf("a malformed BITACORA_ENROLL_CODE must be rejected, got %d: %s", status, out)
	}
	if strings.Contains(out, "tooshort") {
		t.Fatalf("the code must never be echoed: %s", out)
	}
}

func TestInstallerCodeArgumentWarnsAboutProcessList(t *testing.T) {
	out, _ := runInstaller(t, nil, "--hub", goodHub, "--code", "tooshort")
	if !strings.Contains(out, "deprecated") || !strings.Contains(out, "--code-file") {
		t.Fatalf("--code must warn that it is deprecated and name the safe forms: %s", out)
	}
	if strings.Contains(out, "tooshort") {
		t.Fatalf("the code must never be echoed: %s", out)
	}
}

func TestInstallerRejectsTwoCodeSources(t *testing.T) {
	out, status := runInstaller(t, nil, "--hub", goodHub, "--code", "abcdefghijklmnopqrstu", "--code-file", "/nonexistent")
	if status == 0 || !strings.Contains(out, "only one") {
		t.Fatalf("two code sources must be refused, got %d: %s", status, out)
	}
}

const validCode = "abcdefghijklmnopqrstuvwx"

func TestInstallerCodeFileTrailingWhitespaceIsTrimmed(t *testing.T) {
	p := filepath.Join(t.TempDir(), "code")
	if err := os.WriteFile(p, []byte(validCode+" \t\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _ := runInstaller(t, nil, "--hub", goodHub, "--code-file", p)
	if strings.Contains(out, "malformed") || !strings.Contains(out, "Checking this machine") {
		t.Fatalf("trailing whitespace in the code file must be ignored: %s", out)
	}
}

func TestInstallerWarnsAboutLooselyPermissionedCodeFile(t *testing.T) {
	dir := t.TempDir()
	loose := filepath.Join(dir, "loose")
	tight := filepath.Join(dir, "tight")
	for p, mode := range map[string]os.FileMode{loose: 0o644, tight: 0o600} {
		if err := os.WriteFile(p, []byte(validCode+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
	}
	out, _ := runInstaller(t, nil, "--hub", goodHub, "--code-file", loose)
	if !strings.Contains(out, "readable by group or others") || !strings.Contains(out, "Checking this machine") {
		t.Fatalf("a loose code file must warn without failing: %s", out)
	}
	out, _ = runInstaller(t, nil, "--hub", goodHub, "--code-file", tight)
	if strings.Contains(out, "readable by group or others") {
		t.Fatalf("a 0600 file must not warn: %s", out)
	}
}

func TestInstallerRequireCodeFailsWhenNoCodeArrived(t *testing.T) {
	out, status := runInstaller(t, nil, "--hub", goodHub, "--require-code")
	if status == 0 || !strings.Contains(out, "no enrollment code arrived; nothing was changed") {
		t.Fatalf("--require-code without a code must stop and say why, got %d: %s", status, out)
	}
	if strings.Contains(out, "Checking this machine") {
		t.Fatalf("it must stop before the preflight changes or inspects anything: %s", out)
	}
}

func TestInstallerRequireCodeAcceptsEachCodeSource(t *testing.T) {
	file := filepath.Join(t.TempDir(), "code")
	if err := os.WriteFile(file, []byte(validCode+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, run := range map[string]func() (string, int){
		"environment": func() (string, int) {
			return runInstaller(t, []string{"BITACORA_ENROLL_CODE=" + validCode}, "--hub", goodHub, "--require-code")
		},
		"file": func() (string, int) {
			return runInstaller(t, nil, "--hub", goodHub, "--require-code", "--code-file", file)
		},
	} {
		out, _ := run()
		if strings.Contains(out, "no enrollment code arrived") || !strings.Contains(out, "Checking this machine") {
			t.Fatalf("%s: a code that arrived must be accepted by --require-code: %s", name, out)
		}
	}
}

// panelStream runs the real installer exactly as the panel's command feeds
// it: the first line of the script bash reads from stdin exports the code,
// the installer follows.
func panelStream(t *testing.T, firstLine string, args ...string) (string, int) {
	t.Helper()
	script, err := os.ReadFile("install.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", append([]string{"-s", "--"}, args...)...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	cmd.Stdin = strings.NewReader(firstLine + string(script))
	out, err := cmd.CombinedOutput()
	status := 0
	if ee, ok := err.(*exec.ExitError); ok {
		status = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return string(out), status
}

func TestInstallerReadsTheCodeSentAheadOfItOnTheSamePipe(t *testing.T) {
	line := "export BITACORA_ENROLL_CODE=" + validCode + "\n"
	out, _ := panelStream(t, line, "--hub", goodHub, "--require-code")
	if strings.Contains(out, "no enrollment code arrived") || strings.Contains(out, "malformed") || !strings.Contains(out, "Checking this machine") {
		t.Fatalf("the code on the first line of the stream must reach the installer: %s", out)
	}
	if strings.Contains(out, validCode) {
		t.Fatalf("the code must never be echoed: %s", out)
	}

	out, status := panelStream(t, "", "--hub", goodHub, "--require-code")
	if status == 0 || !strings.Contains(out, "no enrollment code arrived") {
		t.Fatalf("a stream without the code must fail clearly, got %d: %s", status, out)
	}

	out, status = panelStream(t, "export BITACORA_ENROLL_CODE=short\n", "--hub", goodHub, "--require-code")
	if status == 0 || !strings.Contains(out, "enrollment code is malformed") {
		t.Fatalf("a malformed code in the stream must be rejected, got %d: %s", status, out)
	}
}
