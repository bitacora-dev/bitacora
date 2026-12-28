package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

// enrollHub is a stand-in for POST /v1/enroll. It records what the agent
// sent, which is how the test asserts the agent offers its existing
// host_id rather than silently accepting a new identity.
type enrollHub struct {
	status     int
	hostID     string
	token      string
	gotCode    string
	gotHostID  string
	calls      int
	bodyIsJSON bool
}

func (h *enrollHub) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.calls++
		var body struct {
			Code   string `json:"code"`
			HostID string `json:"host_id"`
		}
		h.bodyIsJSON = json.NewDecoder(r.Body).Decode(&body) == nil
		h.gotCode, h.gotHostID = body.Code, body.HostID

		status := h.status
		if status == 0 {
			status = http.StatusCreated
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusConflict {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "this host is already enrolled", "code": "host_already_enrolled"})
			return
		}
		if status != http.StatusCreated {
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid or expired enrollment code"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{
			"host_id":      h.hostID,
			"token":        h.token,
			"host_id_path": "/var/lib/bitacora/host_id",
			"token_path":   "/etc/bitacora/token",
		})
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func enrollPaths(t *testing.T) (tokenFile, hostIDPath string) {
	t.Helper()
	// Pinned to "no bitacora group" so the result does not depend on whether
	// the machine running the tests happens to have one.
	pinTokenGroup(t, 0, false)
	dir := t.TempDir()
	return filepath.Join(dir, "etc", "token"), filepath.Join(dir, "lib", "host_id")
}

// pinTokenGroup fixes what lookupTokenGroup answers for the rest of the test.
func pinTokenGroup(t *testing.T, gid int, exists bool) {
	t.Helper()
	original := lookupTokenGroup
	lookupTokenGroup = func() (int, bool, error) { return gid, exists, nil }
	t.Cleanup(func() { lookupTokenGroup = original })
}

// ADR-0032 "Permisos del token": the agent runs as bitacora and the token is
// root-owned, so 0600 would make it unreadable for the one process that
// needs it. With the group present the token ends group-owned by it at 0640.
// The test cannot chown to a real bitacora group without root, so it pins
// the lookup to the test process's own primary group, which any user may
// set on a file it owns.
func TestEnrollLeavesTheTokenGroupReadableWhenTheBitacoraGroupExists(t *testing.T) {
	hub := &enrollHub{hostID: "01JENROLLED", token: "secret-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)
	gid := os.Getgid()
	pinTokenGroup(t, gid, true)

	var stdout, stderr strings.Builder
	err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("enrolling: %v (stderr %q)", err, stderr.String())
	}

	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatalf("stating token file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o640 {
		t.Fatalf("token file mode = %04o, want 0640 (ADR-0032)", perm)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Skip("file ownership is not observable on this platform")
	}
	if int(stat.Gid) != gid {
		t.Fatalf("token file gid = %d, want the bitacora group's %d", stat.Gid, gid)
	}
	if !strings.Contains(stdout.String(), "mode 0640") {
		t.Fatalf("output does not report the 0640 token: %q", stdout.String())
	}
	if strings.Contains(stdout.String(), "secret-token") {
		t.Fatalf("output printed the token: %q", stdout.String())
	}
}

// -force must also narrow a pre-existing world-readable file to the group,
// not keep its old mode with the new group bit added.
func TestEnrollWithForceAndTheBitacoraGroupEndsAt0640(t *testing.T) {
	hub := &enrollHub{hostID: "01JENROLLED", token: "new-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)
	pinTokenGroup(t, os.Getgid(), true)
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o755); err != nil {
		t.Fatalf("creating token dir: %v", err)
	}
	if err := os.WriteFile(tokenFile, []byte("current-token\n"), 0o666); err != nil {
		t.Fatalf("seeding token: %v", err)
	}
	if err := os.Chmod(tokenFile, 0o666); err != nil {
		t.Fatalf("widening seeded token: %v", err)
	}

	var stdout, stderr strings.Builder
	if err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath, "-force"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("enrolling with -force: %v", err)
	}
	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatalf("stating token file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o640 {
		t.Fatalf("token file mode = %04o after -force, want 0640", perm)
	}
}

// Without the group (enroll run before provision-user.sh) the token stays
// 0600 and the output says what is still missing instead of pretending the
// agent can read it.
func TestEnrollWithoutTheBitacoraGroupSaysTheAgentCannotReadTheTokenYet(t *testing.T) {
	hub := &enrollHub{hostID: "01JENROLLED", token: "secret-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)

	var stdout, stderr strings.Builder
	if err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("enrolling: %v", err)
	}
	if !strings.Contains(stdout.String(), "provision-user.sh") {
		t.Fatalf("output does not tell the operator the group is missing: %q", stdout.String())
	}
}

func TestEnrollWritesTheTokenAt0600AndThePersistedHostID(t *testing.T) {
	hub := &enrollHub{hostID: "01JENROLLED", token: "secret-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)

	var stdout, stderr strings.Builder
	err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr)
	if err != nil {
		t.Fatalf("enrolling: %v (stderr %q)", err, stderr.String())
	}

	data, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatalf("reading token file: %v", err)
	}
	if strings.TrimSpace(string(data)) != "secret-token" {
		t.Fatalf("token file holds %q, want the issued token", strings.TrimSpace(string(data)))
	}
	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatalf("stating token file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file mode = %04o, want 0600 (ADR-0008)", perm)
	}

	persisted, err := os.ReadFile(hostIDPath)
	if err != nil {
		t.Fatalf("reading host_id: %v", err)
	}
	if strings.TrimSpace(string(persisted)) != "01JENROLLED" {
		t.Fatalf("host_id = %q, want the one the hub assigned", strings.TrimSpace(string(persisted)))
	}
	if hub.gotCode != "the-code" {
		t.Fatalf("hub received code %q, want the-code", hub.gotCode)
	}
}

// The token is on disk and the hub keeps only its hash, so printing it would
// put it in the terminal scrollback for nothing.
func TestEnrollDoesNotPrintTheToken(t *testing.T) {
	hub := &enrollHub{hostID: "01JENROLLED", token: "secret-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)

	var stdout, stderr strings.Builder
	if err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("enrolling: %v", err)
	}
	if strings.Contains(stdout.String(), "secret-token") {
		t.Fatalf("the token was printed:\n%s", stdout.String())
	}
}

// Reading the code from stdin is the form that keeps it out of the shell
// history and out of the process list.
func TestEnrollReadsTheCodeFromStdin(t *testing.T) {
	hub := &enrollHub{hostID: "01JENROLLED", token: "secret-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)

	for _, args := range [][]string{
		{"-hub", url, "-code", "-", "-token-file", tokenFile, "-host-id-path", hostIDPath},
		{"-hub", url, "-token-file", tokenFile, "-host-id-path", hostIDPath},
	} {
		if err := os.RemoveAll(filepath.Dir(tokenFile)); err != nil {
			t.Fatalf("clearing token dir: %v", err)
		}
		var stdout, stderr strings.Builder
		if err := runEnroll(args, strings.NewReader("piped-code\n"), &stdout, &stderr); err != nil {
			t.Fatalf("%v: enrolling: %v (stderr %q)", args, err, stderr.String())
		}
		if hub.gotCode != "piped-code" {
			t.Fatalf("%v: hub received code %q, want the piped one with its newline trimmed", args, hub.gotCode)
		}
	}
}

// An agent that already has an identity must offer it, so the hub can
// re-enroll it instead of orphaning its history (ADR-0004).
func TestEnrollOffersTheExistingHostID(t *testing.T) {
	hub := &enrollHub{hostID: "01JEXISTING", token: "secret-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)
	if err := os.MkdirAll(filepath.Dir(hostIDPath), 0o755); err != nil {
		t.Fatalf("creating host_id dir: %v", err)
	}
	if err := os.WriteFile(hostIDPath, []byte("01JEXISTING\n"), 0o644); err != nil {
		t.Fatalf("seeding host_id: %v", err)
	}

	var stdout, stderr strings.Builder
	if err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("enrolling: %v", err)
	}
	if hub.gotHostID != "01JEXISTING" {
		t.Fatalf("hub received host_id %q, want the agent's existing one", hub.gotHostID)
	}
}

// Overwriting a working agent's token on a mistyped command would
// disconnect it, and the replaced token cannot be recovered.
func TestEnrollRefusesToOverwriteAnExistingTokenFile(t *testing.T) {
	hub := &enrollHub{hostID: "01JENROLLED", token: "new-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o755); err != nil {
		t.Fatalf("creating token dir: %v", err)
	}
	if err := os.WriteFile(tokenFile, []byte("current-token\n"), 0o600); err != nil {
		t.Fatalf("seeding token: %v", err)
	}

	var stdout, stderr strings.Builder
	err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("an existing token file was overwritten without -force")
	}
	if !strings.Contains(err.Error(), "-force") {
		t.Fatalf("error = %v, want it to name the way out", err)
	}
	data, readErr := os.ReadFile(tokenFile)
	if readErr != nil {
		t.Fatalf("reading token file: %v", readErr)
	}
	if strings.TrimSpace(string(data)) != "current-token" {
		t.Fatalf("token file = %q, want the original left untouched", strings.TrimSpace(string(data)))
	}
}

func TestEnrollOverwritesWithForceAndKeeps0600(t *testing.T) {
	hub := &enrollHub{hostID: "01JENROLLED", token: "new-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0o755); err != nil {
		t.Fatalf("creating token dir: %v", err)
	}
	// Deliberately wider than 0600, which is what -force has to correct.
	if err := os.WriteFile(tokenFile, []byte("current-token\n"), 0o644); err != nil {
		t.Fatalf("seeding token: %v", err)
	}

	var stdout, stderr strings.Builder
	if err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath, "-force"}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("enrolling with -force: %v", err)
	}
	data, err := os.ReadFile(tokenFile)
	if err != nil {
		t.Fatalf("reading token file: %v", err)
	}
	if strings.TrimSpace(string(data)) != "new-token" {
		t.Fatalf("token file = %q, want the replacement", strings.TrimSpace(string(data)))
	}
	info, err := os.Stat(tokenFile)
	if err != nil {
		t.Fatalf("stating token file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("token file mode = %04o after -force, want 0600", perm)
	}
}

// Replacing a host_id detaches the machine from its own history, so it is a
// refusal rather than a silent overwrite — and the token must not be written
// either, or the agent would be left with a credential for another identity.
func TestEnrollRefusesAHostIDThatContradictsTheStoredOne(t *testing.T) {
	hub := &enrollHub{hostID: "01JDIFFERENT", token: "new-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)
	if err := os.MkdirAll(filepath.Dir(hostIDPath), 0o755); err != nil {
		t.Fatalf("creating host_id dir: %v", err)
	}
	if err := os.WriteFile(hostIDPath, []byte("01JEXISTING\n"), 0o644); err != nil {
		t.Fatalf("seeding host_id: %v", err)
	}

	var stdout, stderr strings.Builder
	err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("the stored host_id was replaced without -force")
	}
	if _, statErr := os.Stat(tokenFile); statErr == nil {
		t.Fatal("the token was written even though the enrollment was refused")
	}
}

func TestEnrollReportsARefusedCodeWithoutWritingAnything(t *testing.T) {
	hub := &enrollHub{status: http.StatusUnauthorized}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)

	var stdout, stderr strings.Builder
	err := runEnroll([]string{"-hub", url, "-code", "wrong", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("a refused enrollment reported success")
	}
	if _, statErr := os.Stat(tokenFile); statErr == nil {
		t.Fatal("a refused enrollment still wrote a token file")
	}
	if _, statErr := os.Stat(hostIDPath); statErr == nil {
		t.Fatal("a refused enrollment still wrote a host_id")
	}
}

// A generic code cannot replace a host the hub already has. The operator has
// to be told what to do instead, without the agent matching on prose.
func TestEnrollExplainsHowToReplaceAnAlreadyEnrolledHost(t *testing.T) {
	hub := &enrollHub{status: http.StatusConflict}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)
	if err := os.MkdirAll(filepath.Dir(hostIDPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostIDPath, []byte("01JEXISTING\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr strings.Builder
	err := runEnroll([]string{"-hub", url, "-code", "generic", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr)
	if err == nil {
		t.Fatal("a refused enrollment reported success")
	}
	for _, want := range []string{"already enrolled", "this server's page in the panel", "now spent"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("error = %q, want it to mention %q", err, want)
		}
	}
	if enrollExitCode(err) != enrollExitRefused {
		t.Fatalf("exit code = %d, want %d (definite refusal)", enrollExitCode(err), enrollExitRefused)
	}
	if _, statErr := os.Stat(tokenFile); statErr == nil {
		t.Fatal("a refused enrollment still wrote a token file")
	}
	if got := existingHostID(hostIDPath); got != "01JEXISTING" {
		t.Fatalf("host_id = %q, want it untouched", got)
	}
}

func TestEnrollRequiresAHubURL(t *testing.T) {
	var stdout, stderr strings.Builder
	if err := runEnroll([]string{"-code", "the-code"}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatal("enrolling without -hub reported success")
	}
	if !strings.Contains(stderr.String(), "usage: bitacora-agent enroll") {
		t.Fatalf("stderr = %q, want the usage text", stderr.String())
	}
}

func TestEnrollRequiresACode(t *testing.T) {
	var stdout, stderr strings.Builder
	if err := runEnroll([]string{"-hub", "http://hub.invalid"}, strings.NewReader(""), &stdout, &stderr); err == nil {
		t.Fatal("enrolling with an empty code reported success")
	}
}

func TestEnrollKeepsPrivateTokenWhenGroupChangeFails(t *testing.T) {
	hub := &enrollHub{hostID: "01JENROLLED", token: "secret-token"}
	url := hub.start(t)
	tokenFile, hostIDPath := enrollPaths(t)
	pinTokenGroup(t, os.Getgid(), true)
	original := chownTokenFile
	chownTokenFile = func(*os.File, int) error { return syscall.EPERM }
	t.Cleanup(func() { chownTokenFile = original })
	var stdout, stderr strings.Builder
	if err := runEnroll([]string{"-hub", url, "-code", "the-code", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &stdout, &stderr); err != nil {
		t.Fatalf("enrolling: %v", err)
	}
	info, err := os.Stat(tokenFile)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("token must remain 0600: %v, %v", info, err)
	}
	if !strings.Contains(stderr.String(), syscall.EPERM.Error()) || !strings.Contains(stderr.String(), "0600") {
		t.Fatalf("missing warning: %q", stderr.String())
	}
	if _, err := os.Stat(hostIDPath); err != nil {
		t.Fatalf("missing host ID: %v", err)
	}
}

func TestEnrollExitCodesSeparateARefusalFromAnUnknownOutcome(t *testing.T) {
	stubEnrollWaiting(t)
	for name, tc := range map[string]struct {
		status int
		want   int
	}{
		"rejected code": {http.StatusUnauthorized, enrollExitRefused},
		"unmarked 503":  {http.StatusServiceUnavailable, enrollExitUnknown},
		"unmarked 429":  {http.StatusTooManyRequests, enrollExitUnknown},
		"server error":  {http.StatusInternalServerError, enrollExitUnknown},
		"bad gateway":   {http.StatusBadGateway, enrollExitUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			hub := &enrollHub{status: tc.status}
			url := hub.start(t)
			tokenFile, hostIDPath := enrollPaths(t)
			var out, errOut strings.Builder
			err := runEnroll([]string{"-hub", url, "-code", "c", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &out, &errOut)
			if got := enrollExitCode(err); got != tc.want {
				t.Fatalf("exit code = %d, want %d", got, tc.want)
			}
		})
	}

	t.Run("hub unreachable", func(t *testing.T) {
		tokenFile, hostIDPath := enrollPaths(t)
		var out, errOut strings.Builder
		err := runEnroll([]string{"-hub", "http://127.0.0.1:1", "-code", "c", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &out, &errOut)
		if got := enrollExitCode(err); got != enrollExitUnknown {
			t.Fatalf("exit code = %d, want %d", got, enrollExitUnknown)
		}
	})

	t.Run("local write fails after the hub accepted", func(t *testing.T) {
		hub := &enrollHub{hostID: "01JNEW", token: "tok"}
		url := hub.start(t)
		tokenFile, hostIDPath := enrollPaths(t)
		if err := os.MkdirAll(tokenFile, 0o755); err != nil { // a directory where the token file goes
			t.Fatal(err)
		}
		var out, errOut strings.Builder
		err := runEnroll([]string{"-hub", url, "-code", "c", "-token-file", tokenFile, "-host-id-path", hostIDPath, "-force"}, strings.NewReader(""), &out, &errOut)
		if err == nil || enrollExitCode(err) != enrollExitUnknown {
			t.Fatalf("err = %v exit = %d, want %d", err, enrollExitCode(err), enrollExitUnknown)
		}
	})
}
