package hubauth

// Characterisation tests for the three places that mint a human session today
// (ADR-0035 §6, step 1): local password login, the OIDC callback and the
// ADR-0025 setup/recovery redemption. They pin the observable contract
// (cookie attributes, lifetime, identity and scope, revocation by credential
// generation, audit line) so that moving every site behind one minting
// function cannot change any of it.

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/hubauth/oidctest"
	"github.com/bitacora-dev/bitacora/internal/websecurity"
)

// lockedBuffer lets the hub's handler goroutines write log lines while the
// test reads them, without a data race under -race.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureAuthLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	logs := &lockedBuffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// authLines returns the "authentication event" lines that mention event.
func authLines(logs *lockedBuffer, event string) []string {
	var lines []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, `msg="authentication event"`) && strings.Contains(line, "event="+event+" ") {
			lines = append(lines, line)
		}
	}
	return lines
}

func sessionCookieOf(t *testing.T, cookies []*http.Cookie) *http.Cookie {
	t.Helper()
	for _, cookie := range cookies {
		if cookie.Name == sessionCookie {
			return cookie
		}
	}
	t.Fatalf("no %s cookie among %d cookies", sessionCookie, len(cookies))
	return nil
}

// assertSessionCookie pins every attribute the browser sees.
func assertSessionCookie(t *testing.T, cookie *http.Cookie, secure bool, ttl time.Duration, issuedAt time.Time, slack time.Duration) {
	t.Helper()
	if cookie.Value == "" {
		t.Error("session cookie has no value")
	}
	if cookie.Path != "/" {
		t.Errorf("Path = %q, want /", cookie.Path)
	}
	if !cookie.HttpOnly {
		t.Error("session cookie is not HttpOnly")
	}
	if cookie.Secure != secure {
		t.Errorf("Secure = %t, want %t", cookie.Secure, secure)
	}
	if cookie.SameSite != http.SameSiteLaxMode {
		t.Errorf("SameSite = %v, want Lax", cookie.SameSite)
	}
	if cookie.MaxAge != int(ttl.Seconds()) {
		t.Errorf("MaxAge = %d, want %d", cookie.MaxAge, int(ttl.Seconds()))
	}
	want := issuedAt.Add(ttl)
	if diff := cookie.Expires.Sub(want); diff < -slack-time.Second || diff > slack+time.Second {
		t.Errorf("Expires = %s, want %s (±%s)", cookie.Expires, want, slack)
	}
}

func assertWholeInstallationScope(t *testing.T, identity Identity) {
	t.Helper()
	scope := ScopeFor(identity)
	if !scope.AllHosts.View || !scope.AllHosts.Operate || len(scope.Hosts) != 0 {
		t.Errorf("scope = %#v, want view+operate on every host", scope)
	}
}

// served puts the production security middleware in front of the auth
// routes, which is what records the client address the audit line carries.
func served(auth *Authenticator) http.Handler {
	return websecurity.Middleware(auth.Handler(), websecurity.Config{}, auth.HasSession)
}

func identityFor(auth *Authenticator, cookie *http.Cookie) (Identity, bool) {
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: cookie.Name, Value: cookie.Value})
	return auth.Identity(req)
}

func storedSession(t *testing.T, auth *Authenticator, cookie *http.Cookie) session {
	t.Helper()
	auth.mu.Lock()
	defer auth.mu.Unlock()
	s, ok := auth.sessions.get(cookie.Value)
	if !ok {
		t.Fatal("the session cookie names no stored session")
	}
	return s
}

// initializedLocalStore returns a store with a credential and a fixed clock,
// plus the decoded TOTP key.
func initializedLocalStore(t *testing.T, now time.Time) (*LocalStore, []byte) {
	t.Helper()
	store := newLocalStoreForTest(t)
	secret, _, err := store.Initialize("password")
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	store.now = func() time.Time { return now }
	key, err := totpEncoding.DecodeString(secret)
	if err != nil {
		t.Fatalf("decoding TOTP secret: %v", err)
	}
	return store, key
}

func postLocalLogin(auth *Authenticator, code string) *httptest.ResponseRecorder {
	body := `{"password":"password","totp":"` + code + `"}`
	req := httptest.NewRequest(http.MethodPost, "/auth/local/login", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:40000"
	rec := httptest.NewRecorder()
	served(auth).ServeHTTP(rec, req)
	return rec
}

func TestCharacterizeLocalPasswordSession(t *testing.T) {
	for _, insecure := range []bool{false, true} {
		t.Run(map[bool]string{false: "secure", true: "insecure"}[insecure], func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0).UTC()
			store, key := initializedLocalStore(t, now)
			auth, err := NewWithLocal(context.Background(), Config{InsecureCookies: insecure}, store)
			if err != nil {
				t.Fatalf("NewWithLocal: %v", err)
			}
			auth.now = func() time.Time { return now }
			logs := captureAuthLogs(t)

			rec := postLocalLogin(auth, totpCode(key, now))
			if rec.Code != http.StatusOK {
				t.Fatalf("local login = %d %s", rec.Code, rec.Body.String())
			}
			cookie := sessionCookieOf(t, rec.Result().Cookies())
			assertSessionCookie(t, cookie, !insecure, DefaultSessionTTL, now, 0)

			s := storedSession(t, auth, cookie)
			if !s.expiresAt.Equal(now.Add(12 * time.Hour)) {
				t.Errorf("session expires at %s, want 12 h after login", s.expiresAt)
			}
			if s.localGeneration == nil || *s.localGeneration != 1 {
				t.Errorf("local session generation = %v, want 1", s.localGeneration)
			}
			want := Identity{Source: sourceLocal, Subject: localOperatorSubject, Name: "Local operator"}
			identity, ok := identityFor(auth, cookie)
			if !ok || identity != want {
				t.Fatalf("identity = %#v ok=%t, want %#v", identity, ok, want)
			}
			assertWholeInstallationScope(t, identity)

			lines := authLines(logs, "auth_login_success")
			if len(lines) != 1 || !strings.Contains(lines[0], "method=local subject=local:operator ip=192.0.2.10") {
				t.Errorf("audit lines = %q, want one auth_login_success method=local", lines)
			}

			// Absolute lifetime: valid just before 12 h, gone just after.
			auth.now = func() time.Time { return now.Add(12*time.Hour - time.Second) }
			if _, ok := identityFor(auth, cookie); !ok {
				t.Error("local session ended before 12 h")
			}
			auth.now = func() time.Time { return now.Add(12*time.Hour + time.Second) }
			if _, ok := identityFor(auth, cookie); ok {
				t.Error("local session outlived 12 h")
			}
			auth.now = func() time.Time { return now }

			// Revocation by credential generation.
			if err := store.RotatePassword("rotated-password"); err != nil {
				t.Fatalf("RotatePassword: %v", err)
			}
			if _, ok := identityFor(auth, cookie); ok {
				t.Error("a credential rotation left the local session valid")
			}
		})
	}
}

// oidcHub is the smallest real OIDC round trip: a fake provider, a hub behind
// TLS (so a Secure cookie can travel) and a browser with a cookie jar.
type oidcHub struct {
	auth    *Authenticator
	server  *httptest.Server
	browser *http.Client
	// callbackCookies holds the cookies the callback response set.
	callbackCookies []*http.Cookie
}

func newOIDCHub(t *testing.T, insecure bool, ttl time.Duration) *oidcHub {
	t.Helper()
	provider, err := oidctest.New("bitacora-characterisation")
	if err != nil {
		t.Fatalf("starting fake provider: %v", err)
	}
	t.Cleanup(provider.Close)
	var handler http.Handler
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler.ServeHTTP(w, r) }))
	t.Cleanup(server.Close)
	allow, err := NewAllowlist([]string{"test-subject"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	auth, err := New(context.Background(), Config{
		Issuer:          provider.Issuer(),
		ClientID:        "bitacora-characterisation",
		ClientSecret:    "characterisation-secret",
		RedirectURL:     server.URL + "/auth/callback",
		SessionTTL:      ttl,
		InsecureCookies: insecure,
		Allowlist:       allow,
	})
	if err != nil || auth == nil {
		t.Fatalf("New = %v, %v", auth, err)
	}
	handler = auth.Handler()
	hub := &oidcHub{auth: auth, server: server}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	transport := server.Client().Transport
	hub.browser = &http.Client{
		Jar:       jar,
		Transport: transport,
		CheckRedirect: func(req *http.Request, _ []*http.Request) error {
			if prev := req.Response; prev != nil && prev.Request.URL.Path == "/auth/callback" {
				hub.callbackCookies = prev.Cookies()
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	return hub
}

func (h *oidcHub) signIn(t *testing.T) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.server.URL+"/auth/login?return_to=/fleet", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/html")
	resp, err := h.browser.Do(req)
	if err != nil {
		t.Fatalf("signing in: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != "/fleet" {
		t.Fatalf("callback answered %d to %q, want 302 to /fleet", resp.StatusCode, resp.Header.Get("Location"))
	}
}

func TestCharacterizeOIDCSession(t *testing.T) {
	const ttl = 3 * time.Hour
	for _, insecure := range []bool{false, true} {
		t.Run(map[bool]string{false: "secure", true: "insecure"}[insecure], func(t *testing.T) {
			hub := newOIDCHub(t, insecure, ttl)
			logs := captureAuthLogs(t)
			before := time.Now()
			hub.signIn(t)

			cookie := sessionCookieOf(t, hub.callbackCookies)
			assertSessionCookie(t, cookie, !insecure, ttl, before, 5*time.Second)

			s := storedSession(t, hub.auth, cookie)
			if diff := s.expiresAt.Sub(before.Add(ttl)); diff < 0 || diff > 5*time.Second {
				t.Errorf("session expires at %s, want the configured TTL after sign-in", s.expiresAt)
			}
			if s.localGeneration != nil {
				t.Error("an OIDC session carries a local credential generation")
			}
			if !s.emailVerified {
				t.Error("the email_verified claim was not kept for allowlist re-checks")
			}
			identity, ok := identityFor(hub.auth, cookie)
			want := Identity{Source: sourceOIDC, Subject: "test-subject", Email: "operator@example.test", Name: "Test Operator", allowed: true}
			if !ok || identity != want {
				t.Fatalf("identity = %#v ok=%t, want %#v", identity, ok, want)
			}
			assertWholeInstallationScope(t, identity)

			lines := authLines(logs, "auth_login_success")
			if len(lines) != 1 || !strings.Contains(lines[0], "method=oidc subject=test-subject ip=") {
				t.Errorf("audit lines = %q, want one auth_login_success method=oidc", lines)
			}

			// Lifetime is the configured TTL, not the local 12 h.
			hub.auth.now = func() time.Time { return before.Add(ttl + 10*time.Second) }
			if _, ok := identityFor(hub.auth, cookie); ok {
				t.Error("OIDC session outlived its configured TTL")
			}
		})
	}
}

// runWebSetup drives both ADR-0025 steps and returns the completion response
// plus the TOTP code that confirmed the enrolment.
func runWebSetup(t *testing.T, auth *Authenticator, token string, now time.Time) (*httptest.ResponseRecorder, []byte) {
	t.Helper()
	post := func(path string, body any) *httptest.ResponseRecorder {
		raw, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.RemoteAddr = "192.0.2.20:40000"
		rec := httptest.NewRecorder()
		served(auth).ServeHTTP(rec, req)
		return rec
	}
	rec := post("/auth/setup/begin", map[string]string{"token": token, "username": "setup-user-name", "password": setupTestPassword})
	if rec.Code != http.StatusOK {
		t.Fatalf("setup begin = %d %s", rec.Code, rec.Body.String())
	}
	var begun setupBeginResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &begun); err != nil {
		t.Fatal(err)
	}
	secret, err := totpEncoding.DecodeString(begun.TOTPSecret)
	if err != nil {
		t.Fatal(err)
	}
	rec = post("/auth/setup/complete", map[string]string{"token": token, "enrollment_id": begun.EnrollmentID, "totp": totpCode(secret, now)})
	if rec.Code != http.StatusOK {
		t.Fatalf("setup complete = %d %s", rec.Code, rec.Body.String())
	}
	return rec, secret
}

func TestCharacterizeSetupAndRecoverySession(t *testing.T) {
	for _, insecure := range []bool{false, true} {
		t.Run(map[bool]string{false: "secure", true: "insecure"}[insecure], func(t *testing.T) {
			now := time.Unix(1_700_000_000, 0).UTC()
			store, key := initializedLocalStore(t, now)
			auth, err := NewBoundary(context.Background(), Config{InsecureCookies: insecure}, store)
			if err != nil {
				t.Fatal(err)
			}
			auth.now = func() time.Time { return now }

			// A live local session from before the recovery.
			login := postLocalLogin(auth, totpCode(key, now))
			if login.Code != http.StatusOK {
				t.Fatalf("local login = %d %s", login.Code, login.Body.String())
			}
			oldCookie := sessionCookieOf(t, login.Result().Cookies())

			token, _, err := store.IssueSetupToken(SetupRecovery, time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			logs := captureAuthLogs(t)
			rec, _ := runWebSetup(t, auth, token, now)
			cookie := sessionCookieOf(t, rec.Result().Cookies())
			assertSessionCookie(t, cookie, !insecure, DefaultSessionTTL, now, 0)

			auth.mu.Lock()
			_, oldStillStored := auth.sessions.get(oldCookie.Value)
			auth.mu.Unlock()
			if oldStillStored {
				t.Error("redeeming a recovery token left the previous local session in the store")
			}
			s := storedSession(t, auth, cookie)
			if !s.expiresAt.Equal(now.Add(12 * time.Hour)) {
				t.Errorf("setup session expires at %s, want 12 h", s.expiresAt)
			}
			if s.localGeneration == nil || *s.localGeneration != 2 {
				t.Errorf("setup session generation = %v, want the replaced credential's generation + 1 (2)", s.localGeneration)
			}
			want := Identity{Source: sourceLocal, Subject: localOperatorSubject, Name: "Local operator"}
			identity, ok := identityFor(auth, cookie)
			if !ok || identity != want {
				t.Fatalf("identity = %#v ok=%t, want %#v", identity, ok, want)
			}
			assertWholeInstallationScope(t, identity)

			lines := authLines(logs, "local_setup_completed")
			if len(lines) != 1 || !strings.Contains(lines[0], "kind=recovery subject=local:operator ip=192.0.2.20") {
				t.Errorf("audit lines = %q, want one local_setup_completed kind=recovery", lines)
			}
			if extra := authLines(logs, "auth_login_success"); len(extra) != 0 {
				t.Errorf("setup wrote a login-success line it never wrote before: %q", extra)
			}

			if err := store.RotatePassword("rotated-password"); err != nil {
				t.Fatal(err)
			}
			if _, ok := identityFor(auth, cookie); ok {
				t.Error("a credential rotation left the setup session valid")
			}
		})
	}
}

func TestCharacterizeInstallSession(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	store := newLocalStoreForTest(t)
	store.now = func() time.Time { return now }
	auth, err := NewBoundary(context.Background(), Config{}, store)
	if err != nil {
		t.Fatal(err)
	}
	auth.now = func() time.Time { return now }
	token, _, err := store.IssueSetupToken(SetupInstall, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	logs := captureAuthLogs(t)
	rec, _ := runWebSetup(t, auth, token, now)
	cookie := sessionCookieOf(t, rec.Result().Cookies())
	assertSessionCookie(t, cookie, true, DefaultSessionTTL, now, 0)
	s := storedSession(t, auth, cookie)
	if s.localGeneration == nil || *s.localGeneration != 1 {
		t.Errorf("install session generation = %v, want 1", s.localGeneration)
	}
	lines := authLines(logs, "local_setup_completed")
	if len(lines) != 1 || !strings.Contains(lines[0], "kind=install subject=local:operator") {
		t.Errorf("audit lines = %q, want one local_setup_completed kind=install", lines)
	}
}
