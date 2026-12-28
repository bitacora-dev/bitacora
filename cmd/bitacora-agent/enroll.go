package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// DefaultTokenPath is where ADR-0008 fixes the agent's ingest token:
// /etc/bitacora/token, owner root:bitacora, mode 0640 (ADR-0020, ADR-0032).
const DefaultTokenPath = "/etc/bitacora/token"

// tokenGroupName is the group the unprivileged agent runs as (ADR-0005). The
// token is root-owned, so this group is the only way the agent can read it.
const tokenGroupName = "bitacora"

// chownTokenFile sets the group of the open token file. It is a variable so
// tests can make it fail the way it does for a non-root operator.
var chownTokenFile = func(file *os.File, gid int) error { return file.Chown(-1, gid) }

// lookupTokenGroup resolves tokenGroupName to a gid. ok is false when the
// group does not exist, which is a supported state: enrolling before
// provision-user.sh has run leaves a 0600 token and says so. It is a variable
// so tests can pin the answer instead of depending on the machine's groups.
var lookupTokenGroup = func() (gid int, ok bool, err error) {
	group, err := user.LookupGroup(tokenGroupName)
	if err != nil {
		var unknown user.UnknownGroupError
		if errors.As(err, &unknown) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("resolving group %s: %w", tokenGroupName, err)
	}
	gid, err = strconv.Atoi(group.Gid)
	if err != nil {
		return 0, false, fmt.Errorf("group %s has a non-numeric gid %q", tokenGroupName, group.Gid)
	}
	return gid, true, nil
}

// errHostAlreadyEnrolled is the stable code POST /v1/enroll puts in a 409
// when a general code is presented for a host_id the hub already has. It is
// the wire contract, declared here for the same reason enrollResponse is.
const errHostAlreadyEnrolled = "host_already_enrolled"

// Exit statuses of `bitacora-agent enroll`, which install.sh reads to decide
// what it may tell the operator. 1 (the default) means nothing was sent to
// the hub. The others split what happened once a request left:
//
//   - enrollExitRefused: the hub answered and said no (4xx, or a 503 that says
//     enrollment is not configured), so it changed nothing and the previous
//     enrollment is intact. The code may be spent (a rejected or conflicting
//     one) or not; the operator needs a new one.
//   - enrollExitUnknown: the outcome is unknown. The hub may have committed
//     the enrollment (and revoked the previous credential) while the answer or
//     the local write was lost: a timeout, a network error, a 5xx, an
//     unreadable answer, or a failure writing the files afterwards.
//   - enrollExitBusy: the hub itself stayed too busy for the whole retry
//     budget: every answer was a 429 or 503 carrying one of the hub's busy
//     codes. Those are given before the hub consumes anything, so nothing was
//     enrolled and the code is still valid until it expires: running the same
//     command again in a few seconds is the right move. A 429 or 503 without
//     such a code (a proxy's, say) is enrollExitUnknown.
const (
	enrollExitRefused = 3
	enrollExitUnknown = 4
	enrollExitBusy    = 5
)

// Retry policy for a busy hub. The hub answers 429 (per-client budget) and 503
// (every Argon2id slot taken) before it reads the code's state, and marks them
// with a stable code, so retrying the same request is safe; nothing else is
// retried, because any other answer, including a 429 or 503 without the hub's
// code, may follow a commit whose reply was lost.
const (
	// enrollRetryBudget bounds the total time spent waiting between attempts.
	enrollRetryBudget = 60 * time.Second
	// enrollMaxRetryAfter caps one wait, whatever the hub or a proxy asks for.
	enrollMaxRetryAfter = 20 * time.Second
	// enrollMinWait is the shortest wait, and the first backoff step.
	enrollMinWait = time.Second
)

// enrollSleep and enrollJitter are variables so tests run without waiting.
var (
	enrollSleep = func(ctx context.Context, d time.Duration) error {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// enrollJitter spreads servers that were told to come back at the same
	// second (ten installs started together) over a quarter more time.
	enrollJitter = func(d time.Duration) time.Duration {
		return time.Duration(rand.Int64N(int64(d/4) + 1))
	}
)

// errEnrollNotConfigured is the stable code of the hub's 503 for "this hub has
// no enrollment store". It is the wire contract, declared here like
// errHostAlreadyEnrolled.
const errEnrollNotConfigured = "enrollment_not_configured"

// The stable codes of the hub's own busy answers (hubapi.EnrollErrorRateLimited
// and EnrollErrorVerifierBusy). Only a 429 or 503 carrying one of them is known
// to have been given before the hub consumed the code; a bare 429 or 503 may
// come from a proxy or CDN after the hub committed, so it is an unknown outcome.
const (
	errEnrollRateLimited  = "enroll_rate_limited"
	errEnrollVerifierBusy = "enroll_verifier_busy"
)

// enrollExitError carries one of the statuses above through runEnroll.
type enrollExitError struct {
	code int
	err  error
}

func (e *enrollExitError) Error() string { return e.err.Error() }
func (e *enrollExitError) Unwrap() error { return e.err }

func withExit(code int, err error) error { return &enrollExitError{code: code, err: err} }

// enrollExitCode is the process status for an error from runEnroll.
func enrollExitCode(err error) int {
	var exit *enrollExitError
	if errors.As(err, &exit) {
		return exit.code
	}
	return 1
}

// enrollTimeout bounds each request enrollment makes. It is generous because
// the hub verifies the code with Argon2id (one verification at most) and may have to wait for a free slot. A request that
// times out is never retried: the hub may have committed it.
const enrollTimeout = 30 * time.Second

// enrollUsage is printed when the command is invoked wrongly.
const enrollUsage = `usage: bitacora-agent enroll -hub URL [-code CODE | -code -] [flags]

  -hub URL            hub base URL (also BITACORA_HUB_URL)
  -code CODE           one-time enrollment code; "-" reads it from stdin
                       (also BITACORA_ENROLL_CODE)
  -token-file PATH     where to write the ingest token (default ` + DefaultTokenPath + `)
  -host-id-path PATH   where the persistent host_id lives (default ` + schema.DefaultHostIDPath + `)
  -force               overwrite an existing token file

Prefer "-code -" and pipe the code in: a code passed as an argument ends up
in the shell history and in the process list of every user on the machine.

This is an installer step, run once by the operator. The agent daemon never
runs it and never writes outside /var/lib/bitacora (ADR-0005).
`

// enrollResponse mirrors hubapi.EnrollResponse. It is declared here rather
// than imported because the agent must not depend on a hub-side package:
// this is the wire contract of POST /v1/enroll, which is exactly the kind of
// thing internal/transport exists to own — but the response is JSON on the
// read-side API, not the Protobuf ingest protocol, so it lives with its one
// consumer.
type enrollResponse struct {
	HostID     string `json:"host_id"`
	Token      string `json:"token"`
	HostIDPath string `json:"host_id_path"`
	TokenPath  string `json:"token_path"`
}

type enrollConfig struct {
	hubURL      string
	code        string
	tokenFile   string
	hostIDPath  string
	force       bool
	existingSet bool
}

// runEnroll implements `bitacora-agent enroll`: it exchanges a one-time code
// for this machine's host_id and ingest token, and writes both where the
// daemon expects them (ADR-0008).
//
// It is a separate subcommand rather than a startup mode on purpose. The
// daemon runs unprivileged and may not write /etc/bitacora (ADR-0005), so
// enrolling is an operator action performed once, before the service starts
// — not something a long-running process does to itself.
func runEnroll(args []string, stdin io.Reader, stdout, stderr io.Writer) error {
	cfg, err := parseEnrollConfig(args, stdin, stderr)
	if err != nil {
		return err
	}

	body, err := json.Marshal(map[string]string{"code": cfg.code, "host_id": existingHostID(cfg.hostIDPath)})
	if err != nil {
		return fmt.Errorf("encoding enrollment request: %w", err)
	}

	enrolled, err := requestEnrollmentWithRetry(context.Background(), cfg.hubURL, body, stderr)
	if err != nil {
		return err
	}

	// From here the hub has committed the enrollment, so a failure leaves the
	// outcome unknown to the caller, not refused.
	if err := writeHostID(cfg.hostIDPath, enrolled.HostID, cfg.force); err != nil {
		return withExit(enrollExitUnknown, err)
	}
	groupProblem, err := writeTokenFile(cfg.tokenFile, enrolled.Token, cfg.force)
	if err != nil {
		return withExit(enrollExitUnknown, err)
	}
	groupReadable := groupProblem == nil

	fmt.Fprintf(stdout, "enrolled as %s\n", enrolled.HostID)
	fmt.Fprintf(stdout, "  host_id: %s\n", cfg.hostIDPath)
	if groupReadable {
		fmt.Fprintf(stdout, "  token:   %s (group %s, mode 0640)\n", cfg.tokenFile, tokenGroupName)
	} else {
		fmt.Fprintf(stdout, "  token:   %s (mode 0600)\n", cfg.tokenFile)
	}
	fmt.Fprintln(stdout, "")
	fmt.Fprintln(stdout, "The token is not printed: it is already on disk, and the hub keeps only its")
	fmt.Fprintln(stdout, "Argon2id hash.")
	if !groupReadable {
		fmt.Fprintf(stderr, "warning: the token stays 0600 and the agent may not be able to read it: %v\n", groupProblem)
		fmt.Fprintln(stdout, "The agent may not be able to read the token: run")
		fmt.Fprintln(stdout, "provision-user.sh, then chown root:bitacora and chmod 0640 the token before")
		fmt.Fprintln(stdout, "starting bitacora-agent.")
	}
	return nil
}

func parseEnrollConfig(args []string, stdin io.Reader, stderr io.Writer) (enrollConfig, error) {
	flags := flag.NewFlagSet("bitacora-agent enroll", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var cfg enrollConfig
	flags.StringVar(&cfg.hubURL, "hub", os.Getenv("BITACORA_HUB_URL"), "hub base URL")
	flags.StringVar(&cfg.code, "code", os.Getenv("BITACORA_ENROLL_CODE"), `one-time enrollment code; "-" reads it from stdin`)
	flags.StringVar(&cfg.tokenFile, "token-file", DefaultTokenPath, "where to write the ingest token")
	flags.StringVar(&cfg.hostIDPath, "host-id-path", schema.DefaultHostIDPath, "where the persistent host_id lives")
	flags.BoolVar(&cfg.force, "force", false, "overwrite an existing token file")
	if err := flags.Parse(args); err != nil {
		return enrollConfig{}, err
	}

	if cfg.hubURL == "" {
		fmt.Fprint(stderr, enrollUsage)
		return enrollConfig{}, errors.New("enroll: -hub is required")
	}
	// An empty -code means stdin as well: the code is a secret, and reading
	// it from a pipe is the form that keeps it out of the shell history and
	// out of /proc/<pid>/cmdline, which every user on the machine can read.
	if cfg.code == "" || cfg.code == "-" {
		code, err := readEnrollCode(stdin)
		if err != nil {
			return enrollConfig{}, err
		}
		cfg.code = code
	}
	if cfg.code == "" {
		fmt.Fprint(stderr, enrollUsage)
		return enrollConfig{}, errors.New("enroll: an enrollment code is required")
	}
	return cfg, nil
}

func readEnrollCode(stdin io.Reader) (string, error) {
	// Bounded: this reads a code of under 128 characters (49 today), and an unbounded read on a
	// pipe nobody closes would hang the installer.
	data, err := io.ReadAll(io.LimitReader(stdin, 4096))
	if err != nil {
		return "", fmt.Errorf("reading the enrollment code from stdin: %w", err)
	}
	return strings.TrimSpace(string(data)), nil
}

// existingHostID returns the host_id this machine already has, or "" when it
// has none. Sending it lets the hub re-enroll an agent without handing it a
// second identity, which would orphan its history (ADR-0004).
func existingHostID(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// requestEnrollmentWithRetry makes the enrollment request, repeating it while
// the hub says it is busy (429, or 503 with no word that enrollment is not
// configured). Progress goes to progress and never mentions the code.
func requestEnrollmentWithRetry(ctx context.Context, hubURL string, body []byte, progress io.Writer) (enrollResponse, error) {
	var waited time.Duration
	for attempt := 1; ; attempt++ {
		enrolled, retryAfter, err := requestEnrollment(ctx, hubURL, body)
		if err == nil || retryAfter < 0 {
			return enrolled, err
		}
		wait := enrollWait(attempt, retryAfter)
		wait += enrollJitter(wait)
		if waited+wait > enrollRetryBudget {
			return enrollResponse{}, withExit(enrollExitBusy, fmt.Errorf("the hub is busy and did not accept the request after %d attempts over %s: nothing was enrolled and the code has not been used; run the same command again in a few seconds",
				attempt, waited.Round(time.Second)))
		}
		fmt.Fprintf(progress, "the hub is busy; retrying in %s (attempt %d)\n", wait.Round(100*time.Millisecond), attempt+1)
		if err := enrollSleep(ctx, wait); err != nil {
			return enrollResponse{}, withExit(enrollExitBusy, fmt.Errorf("interrupted while waiting for a busy hub: %w", err))
		}
		waited += wait
	}
}

// enrollWait is how long to wait after the attempt-th busy answer: what the
// hub asked for, or 1 s, 2 s, 4 s... when it did not say, never more than
// enrollMaxRetryAfter.
func enrollWait(attempt int, retryAfter time.Duration) time.Duration {
	if retryAfter > 0 {
		return min(max(retryAfter, enrollMinWait), enrollMaxRetryAfter)
	}
	return min(enrollMinWait<<min(attempt-1, 10), enrollMaxRetryAfter)
}

// busyError marks a refusal the hub gave before touching anything, and how
// long it asked the client to wait (0: it did not say).
type busyError struct{ err error }

func (e *busyError) Error() string { return e.err.Error() }
func (e *busyError) Unwrap() error { return e.err }

// sanitizeDetail makes a response excerpt safe to print: control characters
// (terminal escapes among them) become spaces, runs of whitespace collapse, and
// the result is bounded.
func sanitizeDetail(detail string) string {
	const maxRunes = 200
	out := strings.Join(strings.FieldsFunc(detail, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }), " ")
	if runes := []rune(out); len(runes) > maxRunes {
		out = string(runes[:maxRunes]) + "..."
	}
	return out
}

// parseRetryAfter reads a Retry-After given in seconds. HTTP dates, negative,
// zero or unparsable values mean "not said": the caller backs off by itself.
func parseRetryAfter(value string) time.Duration {
	seconds, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil || seconds <= 0 {
		return 0
	}
	if seconds > int(enrollMaxRetryAfter/time.Second) {
		return enrollMaxRetryAfter
	}
	return time.Duration(seconds) * time.Second
}

// requestEnrollment makes one POST /v1/enroll. retryAfter is negative when
// the failure is final (or the call succeeded), and otherwise the wait the hub
// asked for (0 when it did not say): err is then a *busyError.
func requestEnrollment(ctx context.Context, hubURL string, body []byte) (enrolled enrollResponse, retryAfter time.Duration, err error) {
	ctx, cancel := context.WithTimeout(ctx, enrollTimeout)
	defer cancel()
	endpoint := strings.TrimSuffix(hubURL, "/") + "/v1/enroll"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return enrollResponse{}, -1, fmt.Errorf("building enrollment request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return enrollResponse{}, -1, withExit(enrollExitUnknown, fmt.Errorf("calling %s: %w", endpoint, err))
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusCreated {
		// The hub answers one generic rejection for every bad code, so
		// there is nothing more specific to relay. Reading a bounded
		// prefix keeps a misconfigured URL that serves an HTML page from
		// pasting a whole document into the terminal.
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		var refusal struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(detail, &refusal)
		if resp.StatusCode == http.StatusConflict && refusal.Code == errHostAlreadyEnrolled {
			return enrollResponse{}, -1, withExit(enrollExitRefused, errors.New("this host_id is already enrolled on the hub, and a general enrollment code cannot replace it: "+
				"the code you used is now spent. Open this server's page in the panel, create a new enrollment code for it there, "+
				"and run the enrollment again with that code"))
		}
		failure := fmt.Errorf("enrollment refused by %s: %s: %s", endpoint, resp.Status, sanitizeDetail(string(detail)))
		// Only the hub's own busy answers are known to precede the consumption
		// of the code, so only they are repeated.
		if (resp.StatusCode == http.StatusTooManyRequests && refusal.Code == errEnrollRateLimited) ||
			(resp.StatusCode == http.StatusServiceUnavailable && refusal.Code == errEnrollVerifierBusy) {
			return enrollResponse{}, parseRetryAfter(resp.Header.Get("Retry-After")), &busyError{err: failure}
		}
		// A 429 or 503 without the hub's code is some intermediary's, possibly
		// emitted after the hub committed: unknown. So is any 5xx. Other 4xx,
		// and the hub's permanent "enrollment is not configured", are answered
		// before the hub writes anything.
		code := enrollExitUnknown
		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
		case resp.StatusCode == http.StatusServiceUnavailable:
			if refusal.Code == errEnrollNotConfigured {
				code = enrollExitRefused
			}
		case resp.StatusCode >= 400 && resp.StatusCode < 500:
			code = enrollExitRefused
		}
		return enrollResponse{}, -1, withExit(code, failure)
	}

	if err := json.NewDecoder(resp.Body).Decode(&enrolled); err != nil {
		return enrollResponse{}, -1, withExit(enrollExitUnknown, fmt.Errorf("decoding enrollment response: %w", err))
	}
	if enrolled.HostID == "" || enrolled.Token == "" {
		return enrollResponse{}, -1, withExit(enrollExitUnknown, errors.New("the hub accepted the code but returned no host_id or token"))
	}
	return enrolled, -1, nil
}

// writeTokenFile persists the ingest token, refusing to overwrite an existing
// one unless the operator asked for it. Overwriting silently would disconnect
// a working agent on a mistyped command, and the token it replaced cannot be
// recovered — the hub stores only its hash.
//
// The file ends root:bitacora 0640 when the bitacora group exists (ADR-0020,
// ADR-0032): the agent runs as bitacora and could not read a 0600 root-owned
// token. When the group does not exist, or setting it fails (a non-root
// operator), the token is still written and stays 0600: groupProblem says
// why, and is nil when the file ended 0640. Failing at that point would leave
// a half-enrolled machine, with host_id written and the single-use code spent.
func writeTokenFile(path, token string, force bool) (groupProblem error, err error) {
	gid, hasGroup, err := lookupTokenGroup()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}

	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	// O_EXCL does the refusing, so there is no window between checking for
	// the file and creating it. 0600 is passed to open rather than chmodded
	// afterwards: the token must never exist on disk at a wider mode than
	// its final one, not even for the microsecond in between.
	file, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, fmt.Errorf("%s already exists; pass -force to replace the current token (the old one cannot be recovered)", path)
		}
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	defer file.Close()

	// -force reuses an existing file, which keeps whatever mode and group it
	// already had: narrow it before writing the new secret into it.
	if err := file.Chmod(0o600); err != nil {
		return nil, fmt.Errorf("restricting %s to 0600: %w", path, err)
	}
	if _, err := file.WriteString(token + "\n"); err != nil {
		return nil, fmt.Errorf("writing %s: %w", path, err)
	}
	if err := file.Sync(); err != nil {
		return nil, fmt.Errorf("fsyncing %s: %w", path, err)
	}
	if !hasGroup {
		return fmt.Errorf("group %s does not exist", tokenGroupName), nil
	}
	// The group changes while the file is still 0600, and only then is the
	// group read bit added: at no point is the token readable by a group
	// other than bitacora.
	if err := chownTokenFile(file, gid); err != nil {
		return fmt.Errorf("setting group %s on %s: %w", tokenGroupName, path, err), nil
	}
	if err := file.Chmod(0o640); err != nil {
		return nil, fmt.Errorf("setting %s to 0640: %w", path, err)
	}
	return nil, nil
}

// writeHostID persists the identity the hub assigned. An existing host_id
// that already matches is left alone; one that differs is a refusal rather
// than an overwrite, because replacing it detaches the machine from its own
// history (ADR-0004).
func writeHostID(path, hostID string, force bool) error {
	switch existing := existingHostID(path); {
	case existing == "":
	case existing == hostID:
		return nil
	case !force:
		return fmt.Errorf("%s already holds host_id %s, and the hub enrolled this machine as %s; pass -force to replace it, which detaches this machine from its existing history", path, existing, hostID)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating %s: %w", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(hostID+"\n"), 0o644); err != nil {
		return fmt.Errorf("writing %s: %w", path, err)
	}
	return nil
}
