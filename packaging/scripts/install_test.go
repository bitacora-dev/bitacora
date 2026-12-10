// SPDX-License-Identifier: Apache-2.0

package scripts

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// These tests read install.sh rather than running it: it is a root-only
// script that installs into the machine. check-agent-install.sh runs it for
// real in CI, on a disposable runner.

func readScript(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	return string(data)
}

var minGlibcRe = regexp.MustCompile(`(?m)^\s*(?:local -r )?MIN_GLIBC=([0-9.]+)\s*$`)

// The kit build refuses an agent that needs a newer glibc than its own
// MIN_GLIBC, and the installer refuses a machine older than its own. Only if
// both are the same number does a kit that builds also install.
func TestInstallerAndKitBuildDeclareTheSameGlibcMinimum(t *testing.T) {
	install := minGlibcRe.FindStringSubmatch(readScript(t, "install.sh"))
	build := minGlibcRe.FindStringSubmatch(readScript(t, "build-agent-kit.sh"))
	if install == nil || build == nil {
		t.Fatalf("MIN_GLIBC not found (install.sh: %v, build-agent-kit.sh: %v)", install, build)
	}
	if install[1] != build[1] {
		t.Fatalf("install.sh requires glibc %s, build-agent-kit.sh builds for %s", install[1], build[1])
	}
}

// ADR-0032: a truncated download must run nothing. That holds only if the
// script's top level is a single function definition and the call to it on
// the last line, so a cut anywhere leaves an unterminated function or no
// call at all.
func TestInstallerRunsNothingBeforeItsLastLine(t *testing.T) {
	script := readScript(t, "install.sh")
	lines := strings.Split(strings.TrimRight(script, "\n"), "\n")
	if last := lines[len(lines)-1]; last != `bitacora_install_main "$@"` {
		t.Fatalf("last line = %q, want the call to bitacora_install_main", last)
	}

	depth := 0
	inHeredoc := ""
	for i, line := range lines[:len(lines)-1] {
		if inHeredoc != "" {
			if strings.TrimSpace(line) == inHeredoc {
				inHeredoc = ""
			}
			continue
		}
		if m := regexp.MustCompile(`<<-?'?([A-Z]+)'?`).FindStringSubmatch(line); m != nil {
			inHeredoc = m[1]
		}
		trimmed := strings.TrimSpace(line)
		if depth == 0 && trimmed != "" && !strings.HasPrefix(trimmed, "#") && line != "bitacora_install_main() {" {
			t.Fatalf("line %d runs at top level: %q", i+1, line)
		}
		if line == "bitacora_install_main() {" {
			depth++
		}
		if line == "}" {
			depth--
		}
	}
	if depth != 0 {
		t.Fatalf("unbalanced top-level function (depth %d)", depth)
	}
}

// ADR-0022/0032: the installer never enables the package executor, and never
// creates or reads actions.json. Enabling it stays a manual, per-host step.
func TestInstallerNeverEnablesThePackageExecutor(t *testing.T) {
	script := readScript(t, "install.sh")
	for i, line := range codeLines(script) {
		if strings.Contains(line, "actions.json") {
			t.Fatalf("line %d touches actions.json; the installer must neither create nor read it: %q", i+1, line)
		}
	}
	candidates := regexp.MustCompile(`ENABLE_CANDIDATES="([^"]*)"`).FindStringSubmatch(script)
	if candidates == nil {
		t.Fatal("ENABLE_CANDIDATES not found")
	}
	if strings.Contains(candidates[1], "package-executor") {
		t.Fatalf("ENABLE_CANDIDATES = %q includes the package executor", candidates[1])
	}
	for i, line := range strings.Split(script, "\n") {
		code := strings.TrimSpace(line)
		if strings.HasPrefix(code, "#") {
			continue
		}
		if strings.Contains(code, "systemctl enable") && (strings.Contains(code, "package-executor") || strings.Contains(code, "EXECUTOR")) {
			t.Fatalf("line %d enables the package executor: %q", i+1, line)
		}
	}
}

// The token and the code are credentials: the installer passes the code to
// enroll through a pipe and never prints or reads either. Every use of $code
// must be one of the forms below; anything else is a new use to review.
func TestInstallerDoesNotEchoTheCodeOrTheToken(t *testing.T) {
	script := readScript(t, "install.sh")
	allowed := []string{
		`code=$2`, `code=${1#--code=}`,
		`[ -n "$code" ]`, `[ -z "$code" ]`, `[[ "$code" =~`,
		`printf '%s\n' "$code" | "${dest[bitacora-agent]}" enroll`,
	}
	for i, line := range codeLines(script) {
		rest := line
		for _, a := range allowed {
			rest = strings.ReplaceAll(rest, a, "")
		}
		if strings.Contains(rest, "$code") {
			t.Fatalf("line %d uses the enrollment code in an unreviewed way: %q", i+1, line)
		}
		if strings.Contains(line, "$TOKEN_FILE") && !regexp.MustCompile(`(-e|-token-file|chown root:bitacora|chmod 0640|stat -c '%U:%G %a'|warn) "?\$TOKEN_FILE|rm -f "\$HOST_ID_FILE" "\$TOKEN_FILE"|echo "file \$TOKEN_FILE"|TOKEN_FILE=`).MatchString(line) {
			t.Fatalf("line %d uses the token file in an unreviewed way: %q", i+1, line)
		}
	}
	if !strings.Contains(script, `printf '%s\n' "$code" | "${dest[bitacora-agent]}" enroll`) {
		t.Fatal("the code is not piped into bitacora-agent enroll")
	}
}

// codeLines returns the script's lines with comment-only lines blanked, so
// prose about a file is not mistaken for code that touches it.
func codeLines(script string) []string {
	lines := strings.Split(script, "\n")
	for i, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			lines[i] = ""
		}
	}
	return lines
}

// The kit carries packaging/systemd/ and provision-user.sh unmodified, and
// the installer has no rewritten copy of either.
func TestInstallerCarriesNoCopyOfTheUnitsOrProvisioning(t *testing.T) {
	script := readScript(t, "install.sh")
	for _, marker := range []string{"[Service]", "ExecStart=/usr", "useradd --system"} {
		if strings.Contains(script, marker) {
			t.Fatalf("install.sh contains %q: units and provisioning must come from the kit", marker)
		}
	}
	build := readScript(t, "build-agent-kit.sh")
	for _, want := range []string{"packaging/systemd/*", "packaging/scripts/provision-user.sh", "cmp -s"} {
		if !strings.Contains(build, want) {
			t.Fatalf("build-agent-kit.sh does not copy and compare %q", want)
		}
	}
}
