package hubapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"golang.org/x/time/rate"

	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/internal/websecurity"
)

// DefaultEnrollmentCodeTTL is how long a one-time enrollment code stays
// redeemable. Fifteen minutes is long enough to walk to the other machine
// and paste it, and short enough that a code left in a chat window or a
// terminal scrollback is useless by the time anyone finds it.
const DefaultEnrollmentCodeTTL = 15 * time.Minute

// enrollmentCodeAttempts bounds how often a code is minted again when its
// lookup id turns out to be in use. Two random 80-bit ids colliding is not
// something to see in practice; the bound only keeps a broken store from
// looping.
const enrollmentCodeAttempts = 5

// enrollRateLimit is the per-client budget on POST /v1/enroll. The route is
// reachable without any credential except the code itself, so it is the one
// place in the hub where an unauthenticated stranger can make it do Argon2id
// work — one verify per stored live code, per request.
//
// Guessing is not what this budget is for: a code is 160 bits, so no rate
// makes a guess likely. It bounds the Argon2id work one source can ask for.
// Ten attempts, then one every two seconds, lets an operator enroll a dozen
// servers that share one address (a NAT, a data centre) at once, while one
// source can still only occupy a small part of the enrollment verification
// gate. The budget is charged to the client the hub resolved (see
// Server.ClientAddr), never to a shared proxy: see handleEnroll.
const (
	enrollRatePerSecond = 0.5
	enrollBurst         = 10
)

// EnrollmentIssuer is the write side of the enrollment-code store that
// POST /v1/enrollments needs.
type EnrollmentIssuer interface {
	CreateEnrollmentCode(ctx context.Context, plaintextCode string, code transport.EnrollmentCode) error
	EnrollHost(ctx context.Context, req transport.EnrollmentRequest) (transport.EnrolledHost, error)
}

// CreateEnrollmentResponse is POST /v1/enrollments's body. Code is readable
// exactly once, here: the hub persists only its Argon2id hash and has no
// route that can hand it back.
type CreateEnrollmentResponse struct {
	Code      string    `json:"code"`
	Label     string    `json:"label,omitempty"`
	HostID    string    `json:"host_id,omitempty"`
	ExpiresAt time.Time `json:"expires_at"`
	// EnrollCommand is the command to run on the new machine. It is built
	// here so the documented flow cannot drift from the route that serves
	// it, and it deliberately reads the code from stdin rather than from an
	// argument — see the note in docs/setup/alta-de-agentes.md.
	EnrollCommand string `json:"enroll_command"`
	// AgentKitAvailable says whether this hub serves the agent installer
	// and archive on GET /v1/agent/* (ADR-0032). When false those routes
	// answer 404, and a client must not offer an install command that
	// downloads from them: the hub was built or deployed without the kit.
	AgentKitAvailable bool `json:"agent_kit_available"`
}

// AgentKitStatus reports whether the hub has the ADR-0032 agent kit to
// serve. agentkit.Kit implements it.
type AgentKitStatus interface {
	Available() bool
}

// EnrollResponse is POST /v1/enroll's body: the agent's identity and its
// ingest credential, the only time the plaintext token is readable.
type EnrollResponse struct {
	HostID     string    `json:"host_id"`
	Token      string    `json:"token"`
	CreatedAt  time.Time `json:"created_at"`
	HostIDPath string    `json:"host_id_path"`
	TokenPath  string    `json:"token_path"`
}

// handleCreateEnrollment implements POST /v1/enrollments: it mints a
// one-time code an operator carries to the new machine, so the plaintext
// ingest token never has to be copied by hand at all.
//
// Auth: a signed-in person with ADR-0023 `operate` (authorizeHostMutation).
// A device token is read-only and is not accepted here (ADR-0014).
func (s *Server) handleCreateEnrollment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.Enrollments == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "agent enrollment is not configured")
		return
	}

	var body struct {
		Name   string `json:"name"`
		HostID string `json:"host_id"`
	}
	if !decodeJSONBody(w, r, &body, true) {
		return
	}
	if body.HostID != "" {
		if err := validateHostID(body.HostID); err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if !s.authorizeHostMutation(w, r, body.HostID) {
		return
	}

	expiresAt := time.Now().UTC().Add(DefaultEnrollmentCodeTTL)
	code, err := s.issueEnrollmentCode(r.Context(), transport.EnrollmentCode{
		Label:          body.Name,
		ExpectedHostID: body.HostID,
		ExpiresAt:      expiresAt,
	})
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "storing enrollment code")
		return
	}

	writeJSON(w, http.StatusCreated, CreateEnrollmentResponse{
		Code:          code,
		Label:         body.Name,
		HostID:        body.HostID,
		ExpiresAt:     expiresAt,
		EnrollCommand: enrollCommand(r),
		// Checked per request, not at startup: the kit is a set of files
		// next to the binary, and their presence is what the routes answer.
		AgentKitAvailable: s.AgentKit != nil && s.AgentKit.Available(),
	})
}

// handleEnroll implements POST /v1/enroll: the new machine presents its
// one-time code and receives its host_id and ingest token.
//
// It is the only unauthenticated write route in the hub, which is why
// everything about it is narrow: a strict per-IP budget before any work is
// done, one generic error for every failure, and a code that is verified
// with the same constant-time Argon2id comparison as a token. The response
// says nothing a caller with an invalid code could use — not whether the
// code once existed, not whether it expired, not whether a host_id is known.
func (s *Server) handleEnroll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.Enrollments == nil || s.Hosts == nil {
		writeJSONErrorCode(w, http.StatusServiceUnavailable, EnrollErrorNotConfigured, "agent enrollment is not configured")
		return
	}
	// The budget is per client, and only when there is one client to charge.
	// Behind a reverse proxy that is not configured as trusted, the only
	// address the hub sees is the proxy's, shared by everybody: charging it
	// would let one stranger exhaust the budget of every operator, so no
	// per-client budget is applied (ClientThrottleKey answers ""). What still
	// bounds the work is the enrollment verification gate, which answers 503
	// and the agent retries.
	if key := s.enrollClientKey(r); key != "" {
		if ok, wait := s.enrollLimiter().Allow(key, s.enrollBudgetNow()); !ok {
			w.Header().Set("Retry-After", retryAfterSeconds(wait))
			writeJSONErrorCode(w, http.StatusTooManyRequests, EnrollErrorRateLimited, "too many enrollment attempts")
			return
		}
	}

	var body struct {
		Code   string `json:"code"`
		HostID string `json:"host_id"`
	}
	if !decodeJSONBody(w, r, &body, true) {
		return
	}
	if body.Code == "" {
		// Phrased identically to a wrong code on purpose: "you sent no
		// code" and "your code is not valid" are the same answer here.
		writeJSONError(w, http.StatusUnauthorized, enrollRejection)
		return
	}
	if body.HostID != "" {
		if err := validateHostID(body.HostID); err != nil {
			writeJSONError(w, http.StatusUnauthorized, enrollRejection)
			return
		}
	}

	newID, err := newHostID()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "generating host id")
		return
	}
	token, err := newIngestToken()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "generating ingest token")
		return
	}

	// One call verifies the code and writes the credential. The code is
	// checked before anything about the host is revealed, so "this host
	// already exists" is only ever said to the holder of a valid code.
	enrolled, err := s.Enrollments.EnrollHost(verifyContext(r).Context(), transport.EnrollmentRequest{
		Code:            body.Code,
		PresentedHostID: body.HostID,
		NewHostID:       newID,
		Token:           token,
		HostExists:      s.hostRecordExists,
	})
	switch {
	case err == nil:
	case transport.AbortsVerification(err):
		w.Header().Set("Retry-After", "1")
		writeJSONErrorCode(w, http.StatusServiceUnavailable, EnrollErrorVerifierBusy, "authentication is busy, retry shortly")
		return
	case errors.Is(err, transport.ErrEnrollmentRejected):
		// Unknown, expired or spent code, or a code issued for another host:
		// one answer for all of them.
		writeJSONError(w, http.StatusUnauthorized, enrollRejection)
		return
	case errors.Is(err, transport.ErrHostAlreadyEnrolled):
		writeJSONErrorCode(w, http.StatusConflict, EnrollErrorHostAlreadyEnrolled, hostAlreadyEnrolledMessage)
		return
	default:
		writeJSONError(w, http.StatusInternalServerError, "enrolling host")
		return
	}

	// The credential is committed (and, for a bound code, the previous ones
	// revoked): from here on the answer must carry the token, or the agent
	// is locked out of a host whose old token is already dead. The host
	// record is best effort. If it cannot be written the first ingest batch
	// creates it (RecordHostSeen), without the operator's label.
	s.recordEnrolledHost(r.Context(), enrolled)

	writeJSON(w, http.StatusCreated, EnrollResponse{
		HostID:     enrolled.HostID,
		Token:      token,
		CreatedAt:  time.Now().UTC(),
		HostIDPath: agentHostIDPath,
		TokenPath:  agentTokenPath,
	})
}

// enrollRejection is the single answer every failed enrollment gets.
const enrollRejection = "invalid or expired enrollment code"

// EnrollErrorHostAlreadyEnrolled is the stable machine-readable code
// POST /v1/enroll answers (HTTP 409, "code" field) when a code that is not
// bound to a host is presented for a host_id that already exists. Clients
// switch on it rather than on the message.
const EnrollErrorHostAlreadyEnrolled = "host_already_enrolled"

// The two stable codes of the hub's own "busy" answers on POST /v1/enroll.
// Both are given before the code is looked at or consumed, so repeating the
// request is safe. A client may rely on that only when the code is present: a
// proxy or CDN in front of the hub can emit a bare 429 or 503 of its own, after
// the hub committed.
const (
	EnrollErrorRateLimited  = "enroll_rate_limited"
	EnrollErrorVerifierBusy = "enroll_verifier_busy"
)

// EnrollErrorNotConfigured is the stable code of the 503 POST /v1/enroll
// answers when this hub has no enrollment store. Unlike the busy 503, which
// carries Retry-After and passes by itself, retrying it changes nothing.
const EnrollErrorNotConfigured = "enrollment_not_configured"

const hostAlreadyEnrolledMessage = "this host is already enrolled and the code you used is now spent; to enroll it again, issue a new enrollment code for this server from its page in the panel"

// writeJSONErrorCode is writeJSONError with a stable machine-readable code
// next to the human message.
func writeJSONErrorCode(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": code})
}

// hostRecordAttempts bounds the retries of the host record write after an
// enrollment has committed.
const hostRecordAttempts = 3

// recordEnrolledHost writes the host record of a committed enrollment. A
// host that already has a record keeps its name: replacing a credential does
// not rename the server. A failure is logged (no secrets) and never changes
// the answer.
func (s *Server) recordEnrolledHost(ctx context.Context, enrolled transport.EnrolledHost) {
	if s.HostRecords == nil {
		return
	}
	var err error
	for range hostRecordAttempts {
		if enrolled.Bound {
			var exists bool
			if exists, err = s.HostRecords.HostExists(ctx, enrolled.HostID); err == nil && exists {
				return
			}
			if err != nil {
				continue
			}
		}
		if err = s.HostRecords.CreateHost(ctx, enrolled.HostID, enrolled.Label); err == nil {
			return
		}
	}
	slog.Error("hubapi: storing host record after enrollment; the first ingest will create it", "host_id", enrolled.HostID, "err", err)
}

// hostRecordExists is the relational half of "this host exists" for a
// generic enrollment code. Without a host record store there is nothing
// more to consult.
func (s *Server) hostRecordExists(ctx context.Context, hostID string) (bool, error) {
	if s.HostRecords == nil {
		return false, nil
	}
	return s.HostRecords.HostExists(ctx, hostID)
}

// issueEnrollmentCode mints a code and stores it, minting another when the
// store reports that the lookup id is already in use.
func (s *Server) issueEnrollmentCode(ctx context.Context, intent transport.EnrollmentCode) (string, error) {
	var err error
	for range enrollmentCodeAttempts {
		var code string
		if code, err = transport.NewEnrollmentCode(); err != nil {
			return "", err
		}
		if err = s.Enrollments.CreateEnrollmentCode(ctx, code, intent); err == nil {
			return code, nil
		}
		if !errors.Is(err, transport.ErrEnrollmentCodeIDTaken) {
			return "", err
		}
	}
	return "", err
}

// enrollCommand renders the command for the new machine. The hub URL is
// taken from the request the operator's own browser made, so it is an
// address that demonstrably reaches this hub.
func enrollCommand(r *http.Request) string {
	scheme := "https"
	if r.TLS == nil {
		scheme = "http"
	}
	host := r.Host
	if host == "" {
		host = "HUB-ADDRESS"
	}
	return fmt.Sprintf("bitacora-agent enroll -hub %s://%s -code -", scheme, host)
}

// enrollClientKey is the address the enrollment budget is charged to. The hub
// wires EnrollClientAddr to websecurity.ClientBudgetKey, which honours the
// trusted-proxy configuration; without it ClientAddr is used, and a bare Server
// (tests, embedding) falls back to the socket peer without its ephemeral port,
// which is what the route did before.
func (s *Server) enrollClientKey(r *http.Request) string {
	if s.EnrollClientAddr != nil {
		return s.EnrollClientAddr(r)
	}
	if s.ClientAddr != nil {
		return s.ClientAddr(r)
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// enrollBudgetNow is the clock of the POST /v1/enroll budget.
func (s *Server) enrollBudgetNow() time.Time {
	if s.enrollBudgetClock != nil {
		return s.enrollBudgetClock()
	}
	return time.Now()
}

func (s *Server) enrollLimiter() *websecurity.ClientLimiter {
	s.enrollLimiterOnce.Do(func() {
		s.enrollLimiterValue = websecurity.NewClientLimiter("enroll", rate.Limit(enrollRatePerSecond), enrollBurst)
	})
	return s.enrollLimiterValue
}

// maxJSONBodyBytes caps every JSON request body this API reads. The largest
// legitimate one is a host id plus a label (a few hundred bytes); 16 KiB leaves
// ample headroom while keeping the memory an unauthenticated caller can make
// the hub buffer per request negligible.
const maxJSONBodyBytes = 16 << 10

// decodeJSONBody decodes a request body capped at maxJSONBodyBytes and, on
// failure, writes the response itself: 413 when the cap is exceeded, 400 for
// malformed JSON. When optional is true an empty body is not an error (the
// common "give me a brand new host" case, where http.Request.Body yields
// io.EOF). It reports whether the handler should continue.
func decodeJSONBody(w http.ResponseWriter, r *http.Request, target any, optional bool) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBodyBytes)
	err := json.NewDecoder(r.Body).Decode(target)
	if err == nil || (optional && errors.Is(err, io.EOF)) {
		return true
	}
	writeBodyError(w, err)
	return false
}

// writeBodyError answers a failed body read: 413 for an oversized body, 400
// otherwise.
func writeBodyError(w http.ResponseWriter, err error) {
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	writeJSONError(w, http.StatusBadRequest, "malformed request body")
}
