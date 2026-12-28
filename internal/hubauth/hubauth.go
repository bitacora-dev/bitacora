// Package hubauth implements the optional human authentication boundary of
// ADR-0019 and ADR-0023.
//
// The hub keeps an authentication boundary of its own but never becomes an
// identity provider: there is no registration, no web enrolment and no email
// recovery. Identity comes either from an OIDC provider the operator controls
// or from the single local credential of ADR-0023, whose whole lifecycle lives
// on the server's TTY-only CLI.
//
// ADR-0025 amends the "no web enrolment" rule for one narrow case: a single-use
// token, delivered only through the server's console or a local command, lets
// the web interface create or replace that one credential. The hub wires the
// boundary with NewBoundary, which fails closed: with no login source at all
// it serves only the setup screen. New and NewWithLocal keep returning nil for
// an unconfigured boundary, which is the library-level "no boundary" mode.
package hubauth

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bitacora-dev/bitacora/internal/websecurity"
	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// DefaultSessionTTL bounds how long a browser session survives without going
// back to the provider. It is deliberately short enough that revoking an
// account upstream takes effect the same day.
const DefaultSessionTTL = 12 * time.Hour

// pendingTTL bounds an in-flight login. A user who starts a login and never
// finishes it must not leave state behind for long.
const pendingTTL = 5 * time.Minute

// Pending logins are unauthenticated state, so they are bounded twice.
//
// maxPendingPerSource is the limit that normally bites: one client address
// (websecurity.ClientThrottleKey, which honours the trusted-proxy rules) may
// hold only a few at once, so it cannot crowd out anyone else. A person needs
// one, perhaps a few with several tabs.
//
// maxPendingLogins is a memory backstop sized so the per-source limit trips
// first (it takes thousands of distinct addresses to reach it). When it is hit
// the oldest pending login is evicted instead of refusing the new one:
// refusing would let one burst lock every user out for the whole TTL, whereas
// eviction only costs the oldest in-flight logins, and only for as long as the
// flood is sustained.
const (
	maxPendingLogins    = 16384
	maxPendingPerSource = 10
)

const (
	sessionCookie = "bitacora_session"
	stateCookie   = "bitacora_auth_state"
)

// Config carries the operator-supplied OIDC settings. An empty Issuer,
// ClientID or RedirectURL disables human authentication entirely.
type Config struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	// Scopes defaults to openid+profile+email when empty.
	Scopes []string
	// SessionTTL defaults to DefaultSessionTTL.
	SessionTTL time.Duration
	// InsecureCookies drops the Secure flag from the cookies. It exists for
	// local development over plain HTTP and must stay false in production.
	InsecureCookies bool
	// Allowlist is the set of identities that may sign in. It is mandatory
	// when OIDC is enabled (see Allowlist).
	Allowlist Allowlist
}

// Enabled reports whether the operator configured OIDC. Everything else in
// this package is inert while it returns false.
func (c Config) Enabled() bool {
	return c.Issuer != "" && c.ClientID != "" && c.RedirectURL != ""
}

// Identity is what the hub keeps about a signed-in person: enough to show who
// is looking and to write it into an audit trail, and nothing more.
type Identity struct {
	Source  string `json:"source"`
	Subject string `json:"subject"`
	Email   string `json:"email,omitempty"`
	Name    string `json:"name,omitempty"`

	// allowed marks an OIDC identity the Authenticator has just checked
	// against the allowlist. It is unexported so no other package can forge
	// it; ScopeFor grants an OIDC identity nothing without it.
	allowed bool
}

type session struct {
	identity  Identity
	expiresAt time.Time
	// emailVerified is the id_token's email_verified claim, kept so the
	// allowlist can be re-evaluated against the live session.
	emailVerified bool
	// localGeneration is set only for the local source. A credential rotation
	// changes the persisted generation and invalidates every matching session.
	localGeneration *uint64
}

type pending struct {
	// source is the throttle key of the client that started the login, or ""
	// when the request could not be attributed to one client.
	source    string
	verifier  string
	nonce     string
	returnTo  string
	expiresAt time.Time
}

// Authenticator serves the login endpoints and answers whether a request
// carries a valid human session.
//
// Sessions live in memory: ADR-0003 keeps every layer embedded and a restart
// simply asks people to sign in again, which is a fair trade for not adding a
// session store to a single-maintainer product.
type Authenticator struct {
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth    oauth2.Config
	ttl      time.Duration
	secure   bool
	local    *LocalStore
	issuer   string

	mu                  sync.Mutex
	allow               Allowlist
	maxPending          int
	maxPendingPerSource int
	sessions            map[string]session
	pendings            map[string]pending
	// enrollment is the single in-flight ADR-0025 web setup, if any.
	enrollment *setupEnrollment

	now func() time.Time
}

// New builds an Authenticator by discovering the provider metadata. It returns
// a nil Authenticator and no error when the config is disabled, so callers can
// wire it unconditionally.
func New(ctx context.Context, cfg Config) (*Authenticator, error) {
	return NewWithLocal(ctx, cfg, nil)
}

// NewWithLocal keeps OIDC and local authentication behind one session store.
// Either source can be absent; returning nil still means the human boundary is
// entirely disabled.
func NewWithLocal(ctx context.Context, cfg Config, local *LocalStore) (*Authenticator, error) {
	// IsRequired, not only IsEnabled: an operator who switched the local
	// source on must get the boundary immediately, before the credential
	// exists. Waiting for initialization would leave the dashboard open to
	// whoever reaches the origin during that window.
	localEnabled := local != nil && (local.IsEnabled() || local.IsRequired())
	if !cfg.Enabled() && !localEnabled {
		return nil, nil
	}
	return newAuthenticator(ctx, cfg, local)
}

// NewBoundary is the fail-closed constructor ADR-0025 requires of the hub: it
// always returns an Authenticator, even when neither OIDC nor a local
// credential exists yet. In that state SetupRequired reports true and the hub
// serves nothing but the setup screen, instead of serving its dashboard to
// whoever reaches the origin first.
func NewBoundary(ctx context.Context, cfg Config, local *LocalStore) (*Authenticator, error) {
	if local == nil {
		return nil, errors.New("the human boundary needs a local credential store, even an uninitialized one")
	}
	return newAuthenticator(ctx, cfg, local)
}

func newAuthenticator(ctx context.Context, cfg Config, local *LocalStore) (*Authenticator, error) {
	auth := &Authenticator{
		ttl:      DefaultSessionTTL,
		secure:   !cfg.InsecureCookies,
		issuer:   cfg.Issuer,
		allow:    cfg.Allowlist,
		local:    local,
		sessions: map[string]session{},
		pendings: map[string]pending{},
		now:      time.Now,
	}
	if !cfg.Enabled() {
		return auth, nil
	}
	// Mandatory: with an open provider, an empty allowlist would make every
	// account it authenticates an operator. There is no opt-out.
	if cfg.Allowlist.Empty() {
		return nil, fmt.Errorf("OIDC is enabled but no identity is allowed to sign in: set %s and/or %s (comma-separated); see docs/setup/autenticacion-humana-oidc.md", EnvAllowedSubjects, EnvAllowedEmails)
	}

	provider, err := oidc.NewProvider(ctx, cfg.Issuer)
	if err != nil {
		return nil, fmt.Errorf("discovering OIDC issuer %q: %w", cfg.Issuer, err)
	}

	scopes := cfg.Scopes
	if len(scopes) == 0 {
		scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	}
	ttl := cfg.SessionTTL
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}

	auth.provider = provider
	auth.verifier = provider.Verifier(&oidc.Config{ClientID: cfg.ClientID})
	auth.oauth = oauth2.Config{
		ClientID:     cfg.ClientID,
		ClientSecret: cfg.ClientSecret,
		Endpoint:     provider.Endpoint(),
		RedirectURL:  cfg.RedirectURL,
		Scopes:       scopes,
	}
	auth.ttl = ttl
	return auth, nil
}

// SetAllowlist replaces the allowlist. Sessions of identities that are no
// longer allowed stop working on their next request.
func (a *Authenticator) SetAllowlist(list Allowlist) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.allow = list
}

// Handler serves the authentication endpoints. They are mounted as exact
// paths so they stay reachable without a session.
func (a *Authenticator) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/auth/login", a.handleLogin)
	mux.HandleFunc("/auth/oidc/login", a.handleLogin)
	mux.HandleFunc("/auth/local/login", a.handleLocalLogin)
	mux.HandleFunc("/auth/callback", a.handleCallback)
	mux.HandleFunc("/auth/logout", a.handleLogout)
	mux.HandleFunc("/auth/me", a.handleMe)
	// ADR-0025: redeeming a locally delivered install or recovery token.
	// There is deliberately no route that issues, resends or reveals one.
	mux.HandleFunc("/auth/setup/begin", a.handleSetupBegin)
	mux.HandleFunc("/auth/setup/complete", a.handleSetupComplete)
	return mux
}

// HasSession reports whether the request carries a live session. A nil
// Authenticator answers false, which is what keeps the guard inert when the
// operator did not configure OIDC — callers decide what that means.
func (a *Authenticator) HasSession(r *http.Request) bool {
	_, ok := a.Identity(r)
	return ok
}

// Identity returns the signed-in person behind a request, if any.
func (a *Authenticator) Identity(r *http.Request) (Identity, bool) {
	if a == nil {
		return Identity{}, false
	}
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return Identity{}, false
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[cookie.Value]
	if !ok {
		return Identity{}, false
	}
	if a.now().After(s.expiresAt) {
		return Identity{}, false
	}
	if s.identity.Source == sourceOIDC {
		// Re-checked on every request, so removing an identity from the
		// allowlist ends its session now instead of when the TTL runs out.
		if !a.allow.Allows(s.identity.Subject, s.identity.Email, s.emailVerified) {
			delete(a.sessions, cookie.Value)
			slog.Warn("authentication event", "event", "auth_session_revoked", "method", "oidc", "issuer", a.issuer, "subject", s.identity.Subject, "ip", websecurity.ClientIPString(r), "reason", "no_longer_allowlisted")
			return Identity{}, false
		}
		s.identity.allowed = true
	}
	if s.localGeneration != nil && !a.local.generationValid(*s.localGeneration) {
		delete(a.sessions, cookie.Value)
		return Identity{}, false
	}
	return s.identity, true
}

// SessionExpired reports whether this browser had a known session which has
// reached its absolute lifetime. It consumes the stale entry so subsequent
// requests are ordinary unauthenticated requests.
func (a *Authenticator) SessionExpired(r *http.Request) bool {
	if a == nil {
		return false
	}
	cookie, err := r.Cookie(sessionCookie)
	if err != nil || cookie.Value == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[cookie.Value]
	if !ok || !a.now().After(s.expiresAt) {
		return false
	}
	delete(a.sessions, cookie.Value)
	return true
}

// LoginSources is intentionally limited to source availability. It lets the
// unauthenticated login screen show only viable routes, without exposing any
// account or credential information.
func (a *Authenticator) LoginSources() (local, oidc bool) {
	return a != nil && a.local != nil && a.local.IsEnabled(), a != nil && a.provider != nil
}

// LocalPendingInitialization reports that local authentication is configured
// but no credential exists yet. It is the difference between "this hub has no
// login" and "this hub is waiting for `bitacora-hub auth local init`", which
// is otherwise indistinguishable from the outside and was exactly the state
// that made the deployment look broken.
func (a *Authenticator) LocalPendingInitialization() bool {
	return a != nil && a.local.PendingInitialization()
}

// RequireSession guards a handler with the human boundary. A nil
// Authenticator passes every request through untouched.
func (a *Authenticator) RequireSession(next http.Handler) http.Handler {
	if a == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a.HasSession(r) {
			next.ServeHTTP(w, r)
			return
		}
		// Browsers get sent to the provider; anything expecting data gets a
		// 401 it can act on instead of an HTML redirect it cannot parse.
		if !acceptsHTML(r) {
			writeJSONError(w, http.StatusUnauthorized, "authentication required")
			return
		}
		if a.provider == nil {
			http.Redirect(w, r, "/auth/login?return_to="+url.QueryEscape(r.URL.RequestURI()), http.StatusFound)
			return
		}
		a.startLogin(w, r, r.URL.RequestURI())
	})
}

func (a *Authenticator) handleLogin(w http.ResponseWriter, r *http.Request) {
	if a.provider == nil {
		a.handleLocalLogin(w, r)
		return
	}
	a.startLogin(w, r, r.URL.Query().Get("return_to"))
}

// handleLocalLogin is deliberately the whole local surface: it accepts an
// existing password and a TOTP or recovery code, but never creates, resets, or
// enumerates users. Credential lifecycle stays on the server's TTY-only CLI.
func (a *Authenticator) handleLocalLogin(w http.ResponseWriter, r *http.Request) {
	if a.local == nil {
		writeJSONError(w, http.StatusNotFound, "local authentication is not configured")
		return
	}
	if a.local.PendingInitialization() {
		// Deliberately a dead end. ADR-0023 keeps credential creation on the
		// server's TTY, so there is nothing to offer here: a form that
		// accepted a password would be the self-enrolment this design refuses.
		writeJSONError(w, http.StatusUnauthorized, "local authentication is not initialized")
		return
	}
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, localLoginPage(safeReturnTo(r.URL.Query().Get("return_to"))))
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	username, password, factor, returnTo, err := localLoginInput(w, r)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return
		}
		writeJSONError(w, http.StatusBadRequest, "invalid local login request")
		return
	}
	ip := websecurity.ClientIPString(r)
	generation, err := a.local.AuthenticateUserFromIP(username, password, factor, ip)
	if err != nil {
		reason := "local_authentication_failed"
		status := http.StatusUnauthorized
		if errors.Is(err, ErrLocalAuthLocked) {
			status = http.StatusTooManyRequests
			reason = "local_account_locked"
		}
		if errors.Is(err, ErrLocalAuthThrottled) {
			status = http.StatusTooManyRequests
			reason = "local_account_throttled"
		}
		if errors.Is(err, ErrInvalidLocalCredentials) {
			if lockedUntil, lockErr := a.local.LockedUntil(); lockErr == nil && !lockedUntil.IsZero() {
				status = http.StatusTooManyRequests
			}
		}
		if errors.Is(err, ErrLocalAuthNotInitialized) {
			slog.Warn("authentication event", "event", "auth_login_failure", "method", "local", "subject", localOperatorSubject, "ip", ip, "reason", "local_authentication_not_initialized")
			writeJSONError(w, http.StatusUnauthorized, "local authentication is not initialized")
			return
		}
		if !errors.Is(err, ErrInvalidLocalCredentials) && !errors.Is(err, ErrLocalAuthLocked) && !errors.Is(err, ErrLocalAuthThrottled) && !errors.Is(err, ErrLocalAuthDisabled) {
			status = http.StatusInternalServerError
			reason = "local_authentication_error"
		}
		slog.Warn("authentication event", "event", "auth_login_failure", "method", "local", "subject", localOperatorSubject, "ip", ip, "reason", reason)
		if status == http.StatusTooManyRequests {
			if errors.Is(err, ErrLocalAuthThrottled) {
				delayUntil, delayErr := a.local.GlobalDelayUntil()
				if delayErr == nil {
					delay := time.Until(delayUntil)
					if delay > 0 {
						w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(delay.Seconds())))))
					}
					writeJSON(w, status, map[string]string{"error": "local authentication is temporarily throttled", "retry_after": delayUntil.UTC().Format(time.RFC3339)})
					return
				}
			}
			lockedUntil, lockErr := a.local.LockedUntil()
			if lockErr == nil {
				slog.Warn("authentication event", "event", "auth_lockout", "method", "local", "subject", localOperatorSubject, "ip", ip, "until", lockedUntil.UTC().Format(time.RFC3339))
				writeJSON(w, status, map[string]string{"error": "local account is locked", "locked_until": lockedUntil.Format(time.RFC3339)})
				return
			}
		}
		writeJSONError(w, status, "invalid local credentials")
		return
	}
	sid, err := randomToken()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not create the session")
		return
	}
	a.mu.Lock()
	a.sweepLocked()
	a.sessions[sid] = session{
		identity:        Identity{Source: sourceLocal, Subject: localOperatorSubject, Name: "Local operator"},
		expiresAt:       a.now().Add(DefaultSessionTTL),
		localGeneration: &generation,
	}
	a.mu.Unlock()
	slog.Info("authentication event", "event", "auth_login_success", "method", "local", "subject", localOperatorSubject, "ip", ip)
	http.SetCookie(w, a.cookie(sessionCookie, sid, DefaultSessionTTL))
	if acceptsHTML(r) || r.Header.Get("Content-Type") == "application/x-www-form-urlencoded" {
		http.Redirect(w, r, safeReturnTo(returnTo), http.StatusFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(Identity{Source: sourceLocal, Subject: localOperatorSubject, Name: "Local operator"})
}

// maxLoginBodyBytes caps a local login request (JSON or form).
const maxLoginBodyBytes = 16 << 10

func localLoginInput(w http.ResponseWriter, r *http.Request) (username, password, factor, returnTo string, err error) {
	// A login form is a few short fields; the cap keeps an unauthenticated
	// caller from making the hub buffer an arbitrary body.
	r.Body = http.MaxBytesReader(w, r.Body, maxLoginBodyBytes)
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		var body struct {
			Username     string `json:"username"`
			Password     string `json:"password"`
			TOTP         string `json:"totp"`
			RecoveryCode string `json:"recovery_code"`
			ReturnTo     string `json:"return_to"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err = decoder.Decode(&body); err != nil {
			return "", "", "", "", err
		}
		if err = decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
			return "", "", "", "", errors.New("multiple JSON values")
		}
		if (body.TOTP == "") == (body.RecoveryCode == "") {
			return "", "", "", "", errors.New("one second factor is required")
		}
		if body.TOTP != "" {
			return body.Username, body.Password, body.TOTP, body.ReturnTo, nil
		}
		return body.Username, body.Password, body.RecoveryCode, body.ReturnTo, nil
	}
	if err = r.ParseForm(); err != nil {
		return "", "", "", "", err
	}
	factor = r.Form.Get("totp")
	if recovery := r.Form.Get("recovery_code"); recovery != "" {
		if factor != "" {
			return "", "", "", "", errors.New("one second factor is required")
		}
		factor = recovery
	}
	if factor == "" {
		return "", "", "", "", errors.New("second factor is required")
	}
	return r.Form.Get("username"), r.Form.Get("password"), factor, r.Form.Get("return_to"), nil
}

func localLoginPage(returnTo string) string {
	return `<!doctype html><html lang="en"><head><meta charset="utf-8"><link rel="icon" href="/favicon.ico" sizes="any"><link rel="icon" type="image/png" sizes="32x32" href="/favicon-32.png"><link rel="apple-touch-icon" href="/icon-180.png"><title>Bitácora sign in</title></head><body><form method="post" action="/auth/local/login"><input type="hidden" name="return_to" value="` + html.EscapeString(returnTo) + `"><label>Username <input name="username" autocomplete="username"></label><label>Password <input name="password" type="password" autocomplete="current-password" required></label><label>Authentication code <input name="totp" inputmode="numeric" autocomplete="one-time-code" required></label><button type="submit">Sign in</button></form></body></html>`
}

func (a *Authenticator) startLogin(w http.ResponseWriter, r *http.Request, returnTo string) {
	state, err := randomToken()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not start login")
		return
	}
	nonce, err := randomToken()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "could not start login")
		return
	}
	verifier := oauth2.GenerateVerifier()

	a.mu.Lock()
	a.sweepLocked()
	source := websecurity.ThrottleGroup(websecurity.ClientThrottleKey(r))
	if retry, refused := a.admitPendingLocked(source); refused {
		a.mu.Unlock()
		w.Header().Set("Retry-After", strconv.Itoa(retry))
		writeJSONError(w, http.StatusTooManyRequests, "too many logins in progress from this address, try again later")
		return
	}
	a.pendings[state] = pending{
		source:    source,
		verifier:  verifier,
		nonce:     nonce,
		returnTo:  safeReturnTo(returnTo),
		expiresAt: a.now().Add(pendingTTL),
	}
	a.mu.Unlock()

	// The state also travels in a cookie so a callback carrying someone
	// else's state cannot complete a login in this browser.
	http.SetCookie(w, a.cookie(stateCookie, state, pendingTTL))
	url := a.oauth.AuthCodeURL(state,
		oidc.Nonce(nonce),
		oauth2.S256ChallengeOption(verifier),
	)
	http.Redirect(w, r, url, http.StatusFound)
}

// admitPendingLocked enforces the per-source limit and the global backstop
// before a new pending login is stored, in one pass over the table. source is
// already grouped (IPv6 by /64). It returns the Retry-After seconds and true
// when this source is over its share.
//
// An unattributable source ("", for instance behind an untrusted private
// proxy) is not limited per source, because keying on a shared peer would let
// anyone lock everybody out; it is admitted, and counts as one bucket for
// eviction. At the backstop the victim is the oldest login of the source
// holding the most, so a flood mostly evicts its own entries and a light
// source's login is never taken while a heavier source exists. The caller
// holds a.mu.
func (a *Authenticator) admitPendingLocked(source string) (retryAfter int, refused bool) {
	perSource := a.maxPendingPerSource
	if perSource <= 0 {
		perSource = maxPendingPerSource
	}
	global := a.maxPending
	if global <= 0 {
		global = maxPendingLogins
	}
	type bucket struct {
		count  int
		oldest string
		expiry time.Time
	}
	buckets := map[string]*bucket{}
	for state, p := range a.pendings {
		b := buckets[p.source]
		if b == nil {
			b = &bucket{oldest: state, expiry: p.expiresAt}
			buckets[p.source] = b
		} else if p.expiresAt.Before(b.expiry) {
			b.oldest, b.expiry = state, p.expiresAt
		}
		b.count++
	}
	if own := buckets[source]; source != "" && own != nil && own.count >= perSource {
		return max(1, int(math.Ceil(own.expiry.Sub(a.now()).Seconds()))), true
	}
	if len(a.pendings) >= global {
		var heaviest *bucket
		for _, b := range buckets {
			if heaviest == nil || b.count > heaviest.count || (b.count == heaviest.count && b.expiry.Before(heaviest.expiry)) {
				heaviest = b
			}
		}
		delete(a.pendings, heaviest.oldest)
	}
	return 0, false
}

func (a *Authenticator) handleCallback(w http.ResponseWriter, r *http.Request) {
	if errParam := r.URL.Query().Get("error"); errParam != "" {
		auditLoginFailure(r, "oidc", "provider_rejected")
		writeJSONError(w, http.StatusUnauthorized, "provider rejected the login: "+errParam)
		return
	}

	state := r.URL.Query().Get("state")
	stateFromCookie, err := r.Cookie(stateCookie)
	if state == "" || err != nil || stateFromCookie.Value != state {
		auditLoginFailure(r, "oidc", "invalid_state")
		writeJSONError(w, http.StatusBadRequest, "invalid authentication state")
		return
	}
	http.SetCookie(w, a.expiredCookie(stateCookie))

	a.mu.Lock()
	p, ok := a.pendings[state]
	delete(a.pendings, state)
	expired := ok && a.now().After(p.expiresAt)
	a.mu.Unlock()
	if !ok || expired {
		auditLoginFailure(r, "oidc", "expired_or_unknown_state")
		writeJSONError(w, http.StatusBadRequest, "invalid authentication state")
		return
	}

	code := r.URL.Query().Get("code")
	if code == "" {
		auditLoginFailure(r, "oidc", "missing_code")
		writeJSONError(w, http.StatusBadRequest, "missing authorization code")
		return
	}

	token, err := a.oauth.Exchange(r.Context(), code, oauth2.VerifierOption(p.verifier))
	if err != nil {
		auditLoginFailure(r, "oidc", "code_exchange_failed")
		writeJSONError(w, http.StatusUnauthorized, "could not exchange the authorization code")
		return
	}
	rawID, ok := token.Extra("id_token").(string)
	if !ok || rawID == "" {
		auditLoginFailure(r, "oidc", "missing_id_token")
		writeJSONError(w, http.StatusUnauthorized, "provider returned no id_token")
		return
	}
	idToken, err := a.verifier.Verify(r.Context(), rawID)
	if err != nil {
		auditLoginFailure(r, "oidc", "id_token_verification_failed")
		writeJSONError(w, http.StatusUnauthorized, "could not verify the id_token")
		return
	}
	if idToken.Nonce != p.nonce {
		auditLoginFailure(r, "oidc", "nonce_mismatch")
		writeJSONError(w, http.StatusUnauthorized, "id_token nonce does not match")
		return
	}

	// OIDC Core requires sub; without it there is no identity to authorize.
	if strings.TrimSpace(idToken.Subject) == "" {
		auditLoginDenied(r, a.issuer, idToken.Subject, "missing_subject")
		writeForbidden(w)
		return
	}
	// Optional claims are decoded one by one: a malformed email or
	// email_verified only disables the email match (deny by default), and a
	// malformed name becomes empty. None of them blocks a subject match.
	var raw map[string]json.RawMessage
	if err := idToken.Claims(&raw); err != nil {
		auditLoginDenied(r, a.issuer, idToken.Subject, "malformed_claims")
		writeForbidden(w)
		return
	}
	var email, name string
	var verified bool
	if json.Unmarshal(raw["email"], &email) != nil {
		email = ""
	}
	if json.Unmarshal(raw["name"], &name) != nil {
		name = ""
	}
	// Only the JSON boolean true counts.
	if json.Unmarshal(raw["email_verified"], &verified) != nil {
		verified = false
	}
	emailVerified := verified && email != ""
	a.mu.Lock()
	allowed := a.allow.Allows(idToken.Subject, email, emailVerified)
	a.mu.Unlock()
	if !allowed {
		// Logged with issuer and subject so the operator can copy the sub
		// into the allowlist; never with a token. The response says nothing
		// about the list.
		auditLoginDenied(r, a.issuer, idToken.Subject, "not_allowlisted")
		writeForbidden(w)
		return
	}

	sid, err := randomToken()
	if err != nil {
		auditLoginFailure(r, "oidc", "session_creation_failed")
		writeJSONError(w, http.StatusInternalServerError, "could not create the session")
		return
	}
	a.mu.Lock()
	a.sweepLocked()
	a.sessions[sid] = session{
		identity:      Identity{Source: sourceOIDC, Subject: idToken.Subject, Email: email, Name: name},
		emailVerified: emailVerified,
		expiresAt:     a.now().Add(a.ttl),
	}
	a.mu.Unlock()

	slog.Info("authentication event", "event", "auth_login_success", "method", "oidc", "subject", idToken.Subject, "ip", websecurity.ClientIPString(r))
	http.SetCookie(w, a.cookie(sessionCookie, sid, a.ttl))
	http.Redirect(w, r, p.returnTo, http.StatusFound)
}

func auditLoginDenied(r *http.Request, issuer, subject, reason string) {
	slog.Warn("authentication event", "event", "auth_login_denied", "method", "oidc", "issuer", issuer, "subject", subject, "ip", websecurity.ClientIPString(r), "reason", reason)
}

// writeForbidden answers a sign-in the provider accepted but this hub does
// not. It is the same page for every denial reason and names no setting.
func writeForbidden(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusForbidden)
	_, _ = io.WriteString(w, `<!doctype html><html lang="en"><head><meta charset="utf-8"><title>Access denied</title></head><body><h1>Access denied</h1><p>This account is not authorized to use this hub. Ask the hub operator for access.</p></body></html>`)
}

func auditLoginFailure(r *http.Request, method, reason string) {
	slog.Warn("authentication event", "event", "auth_login_failure", "method", method, "ip", websecurity.ClientIPString(r), "reason", reason)
}

func (a *Authenticator) handleLogout(w http.ResponseWriter, r *http.Request) {
	identity, hasIdentity := a.Identity(r)
	if cookie, err := r.Cookie(sessionCookie); err == nil && cookie.Value != "" {
		a.mu.Lock()
		delete(a.sessions, cookie.Value)
		a.mu.Unlock()
	}
	http.SetCookie(w, a.expiredCookie(sessionCookie))
	if hasIdentity {
		slog.Info("authentication event", "event", "auth_logout", "method", identity.Source, "subject", identity.Subject, "ip", websecurity.ClientIPString(r))
	}
	w.WriteHeader(http.StatusNoContent)
}

func (a *Authenticator) handleMe(w http.ResponseWriter, r *http.Request) {
	identity, ok := a.Identity(r)
	if !ok {
		local, oidc := a.LoginSources()
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"error":                        "no active session",
			"local_enabled":                local,
			"oidc_enabled":                 oidc,
			"local_pending_initialization": a.LocalPendingInitialization(),
			"setup_required":               a.SetupRequired(),
			"setup_available":              a.SetupRequired() && a.SetupAvailable(),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(identity)
}

// sweepLocked drops expired sessions and abandoned logins. It runs on the
// write paths so an idle hub does not keep a goroutine alive just to tidy up.
func (a *Authenticator) sweepLocked() {
	now := a.now()
	for id, s := range a.sessions {
		if now.After(s.expiresAt) {
			delete(a.sessions, id)
		}
	}
	for state, p := range a.pendings {
		if now.After(p.expiresAt) {
			delete(a.pendings, state)
		}
	}
}

func (a *Authenticator) cookie(name, value string, ttl time.Duration) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		Secure:   a.secure,
		SameSite: http.SameSiteLaxMode,
		Expires:  a.now().Add(ttl),
		MaxAge:   int(ttl.Seconds()),
	}
}

func (a *Authenticator) expiredCookie(name string) *http.Cookie {
	return &http.Cookie{
		Name:     name,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		Secure:   a.secure,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   -1,
	}
}

// safeReturnTo keeps a login redirect inside this hub. An absolute URL in
// return_to would turn the login endpoint into an open redirect.
func safeReturnTo(candidate string) string {
	if candidate == "" || !strings.HasPrefix(candidate, "/") || strings.HasPrefix(candidate, "//") {
		return "/"
	}
	return candidate
}

func acceptsHTML(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "text/html")
}

func randomToken() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", errors.New("could not read random bytes")
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func writeJSONError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
