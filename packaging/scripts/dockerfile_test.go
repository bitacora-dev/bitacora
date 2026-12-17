// SPDX-License-Identifier: Apache-2.0

package scripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

func TestKitBuildRejectsNonAMD64Compiler(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{
		"gcc": "#!/bin/sh\necho aarch64-linux-gnu\n",
		"go":  "#!/bin/sh\necho unexpected-go-build >&2\nexit 1\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("bash", "build-agent-kit.sh", "../..", filepath.Join(dir, "out"), "unknown")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "CC=gcc")
	output, err := cmd.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "compiler must target linux/amd64") {
		t.Fatalf("expected actionable compiler error, got %v: %s", err, output)
	}
}
