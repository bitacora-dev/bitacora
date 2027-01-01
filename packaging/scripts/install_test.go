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

// ADR-0032: the command the panel renders evaluates a response only if it
// starts with these two lines and ends with this last one, byte for byte
// (web/src/agentInstall.ts, INSTALLER_GUARD), so a cut, empty or foreign body
// is never interpreted by a shell. Changing them breaks every install.
func TestInstallerCarriesTheMarkersTheCommandChecks(t *testing.T) {
	script := readScript(t, "install.sh")
	if !strings.HasPrefix(script, "#!/usr/bin/env bash\n# bitacora-installer:begin\n") {
		t.Fatalf("install.sh must start with the shebang and then the line %q", "# bitacora-installer:begin")
	}
	if !strings.HasSuffix(script, "\n# bitacora-installer:end\n") {
		t.Fatalf("install.sh must end with the line %q and its newline", "# bitacora-installer:end")
	}
	for _, marker := range []string{"begin", "end"} {
		re := regexp.MustCompile(`(?m)^# bitacora-installer:` + marker + `$`)
		if n := len(re.FindAllString(script, -1)); n != 1 {
			t.Fatalf("the line %q appears %d times in install.sh, want once", "# bitacora-installer:"+marker, n)
		}
	}
}

// ADR-0032: a truncated download must run nothing, even when install.sh is
// piped straight into bash without the panel's guard. That holds only if the
// script's top level is a single function definition and the call to it on
// the line before the end marker, so a cut anywhere leaves an unterminated
// function or no call at all.
func TestInstallerRunsNothingBeforeItsLastLine(t *testing.T) {
	script := readScript(t, "install.sh")
	lines := strings.Split(strings.TrimRight(script, "\n"), "\n")
	if last := lines[len(lines)-1]; last != "# bitacora-installer:end" {
		t.Fatalf("last line = %q, want the end marker", last)
	}
	lines = lines[:len(lines)-1]
	if last := lines[len(lines)-1]; last != `bitacora_install_main "$@"` {
		t.Fatalf("line before the end marker = %q, want the call to bitacora_install_main", last)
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
		`code=$2`, `code=${1#--code=}`, `code=$BITACORA_ENROLL_CODE`,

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

// Helpers before the key-stripping fix wrote WireGuard private and preshared
// keys to vpn.json. The installer must remove that file on every run, whether
// or not the VPN timer is enabled, so it is never wrapped in a condition.
func TestInstallerRemovesStaleVPNSpoolUnconditionally(t *testing.T) {
	lines := strings.Split(readScript(t, "install.sh"), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "rm -f /var/lib/bitacora/spool/vpn.json" {
			continue
		}
		if indent := len(line) - len(strings.TrimLeft(line, " ")); indent != 2 {
			t.Fatalf("line %d: the vpn.json removal must sit at the top level of main, not inside a conditional: %q", i+1, line)
		}
		return
	}
	t.Fatal("install.sh does not remove /var/lib/bitacora/spool/vpn.json")
}

// bitacora-agent enroll exits 5 when the hub stayed busy (429 or 503) for the
// whole retry budget. The hub answered before consuming the code, so the
// installer must say that nothing was enrolled and the same command can be
// run again, in both the fresh and the replace paths, and must not claim the
// hub rejected the code.
func TestInstallerReportsABusyHubAccurately(t *testing.T) {
	script := readScript(t, "install.sh")
	if got := strings.Count(script, `[ "$enroll_status" -eq 5 ]`); got != 2 {
		t.Fatalf("install.sh handles enroll status 5 in %d places, want 2 (fresh and replace)", got)
	}
	for _, want := range []string{
		"the hub was too busy to enroll this machine; nothing was enrolled",
		"The enrollment code was not used and stays valid until it expires",
		"Run the same command again in a few seconds",
	} {
		if got := strings.Count(script, want); got != 2 {
			t.Fatalf("%q appears %d times, want 2", want, got)
		}
	}
	// Statuses 3 and 4 keep their meaning: 4 is still the unknown outcome.
	if !strings.Contains(script, `[ "$enroll_status" -eq 4 ]`) {
		t.Fatal("the unknown-outcome status 4 is no longer handled")
	}
	// The busy branch comes before the generic "did not accept" message in
	// each path, or it would never be reached.
	busy := strings.Index(script, `[ "$enroll_status" -eq 5 ]`)
	if refused := strings.Index(script, `die "the hub did not accept the enrollment code; the previous`); busy < 0 || refused < 0 || busy > refused {
		t.Fatal("status 5 is handled after the generic refusal")
	}
}

// An unknown outcome (status 4) on a fresh install must not be reported as a
// rejected code: the hub may have accepted it.
func TestInstallerReportsAnUnknownFreshOutcomeAsUnknown(t *testing.T) {
	script := readScript(t, "install.sh")
	if !strings.Contains(script, "the enrollment did not finish and its outcome is unknown; the hub may already have accepted the code") {
		t.Fatal("a fresh install with enroll status 4 is reported as a rejected code")
	}
}
