package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
	"github.com/bitacora-dev/bitacora/internal/hubauth/oidctest"
	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

// serveHub runs a hub on a loopback port and returns its base URL.
func serveHub(t *testing.T, h *hub) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	httpSrv := &http.Server{Handler: h2c.NewHandler(h.handler, &http2.Server{})}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})
	return "http://" + ln.Addr().String()
}

func enableOIDC(t *testing.T) *oidctest.Provider {
	t.Helper()
	provider, err := oidctest.New("bitacora-hub")
	if err != nil {
		t.Fatalf("starting fake provider: %v", err)
	}
	t.Cleanup(provider.Close)

	t.Setenv(hubauth.EnvIssuer, provider.Issuer())
	t.Setenv(hubauth.EnvClientID, "bitacora-hub")
	t.Setenv(hubauth.EnvClientSecret, "test-secret")
	t.Setenv(hubauth.EnvRedirectURL, "http://hub.example.invalid/auth/callback")
	// OIDC without an allowlist refuses to start, so every OIDC test names
	// the fake provider's subject as the one person who may sign in.
	t.Setenv(hubauth.EnvAllowedSubjects, provider.Subject)
	t.Setenv(hubauth.EnvInsecureCookies, "true")
	return provider
}

// This is the regression that matters most in ADR-0019. Agents authenticate to
// /v1/ingest with the machine tokens of ADR-0008. If human authentication ever
// reaches that path, every agent goes silent at once while the hub keeps
// looking perfectly healthy — the same kind of silent blindness journald had.
func TestIngestKeepsWorkingWithHumanAuthEnabled(t *testing.T) {
	enableOIDC(t)

	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub with OIDC configured: %v", err)
	}
	defer h.Close()

	const hostID = "host-with-oidc"
	if err := h.tokens.AddToken(hostID, "machine-token"); err != nil {
		t.Fatalf("adding ingest token: %v", err)
	}

	baseURL := serveHub(t, h)
	client := &transport.Client{BaseURL: baseURL, Token: "machine-token"}
	if _, err := client.Send(context.Background(), &bitacorapb.Batch{
		BatchId: ulid.Make().String(),
		HostId:  hostID,
		LogLines: []*bitacorapb.LogLine{{
			TsMs:    time.Now().UnixMilli(),
			HostId:  hostID,
			Source:  "journald",
			Message: "agent still reporting with human auth on",
		}},
	}); err != nil {
		t.Fatalf("ingest broke with human authentication enabled: %v", err)
	}
}

// The companion of the test above: proving ingest survived is only meaningful
// if authentication was actually switched on.
func TestUIRedirectsToTheProviderWhenHumanAuthIsEnabled(t *testing.T) {
	enableOIDC(t)

	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub with OIDC configured: %v", err)
	}
	defer h.Close()

	baseURL := serveHub(t, h)
	req, err := http.NewRequest(http.MethodGet, baseURL+"/", nil)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Accept", "text/html")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("requesting the UI: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusFound {
		t.Fatalf("the UI answered %d without a session, want a redirect to the login", resp.StatusCode)
	}
	if location := resp.Header.Get("Location"); location == "" {
		t.Fatal("the redirect carried no Location header")
	}
}

// A configured local credential is a human identity source just like OIDC, so
// the production wiring must also enable ADR-0022's action store. A 401 proves
// the route is wired but still requires a real authenticated human.
func TestLocalAuthEnablesActionStore(t *testing.T) {
	store := hubauth.NewLocalStore(t.TempDir()+"/local-auth.json", t.TempDir()+"/local-auth.key")
	if _, _, err := store.Initialize("password"); err != nil {
		t.Fatalf("initializing local authentication: %v", err)
	}
	h, err := newHubWithLocalAuth(t.TempDir(), store)
	if err != nil {
		t.Fatalf("newHub with local authentication: %v", err)
	}
	defer h.Close()
	recorder := httptest.NewRecorder()
	h.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/v1/actions/package-operations", nil))
	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf("action route status = %d, want %d (configured action store)", recorder.Code, http.StatusUnauthorized)
	}
}

func TestLocalAuthServesTheEmbeddedLoginShellWithoutASession(t *testing.T) {
	store := hubauth.NewLocalStore(t.TempDir()+"/local-auth.json", t.TempDir()+"/local-auth.key")
	if _, _, err := store.Initialize("password"); err != nil {
		t.Fatalf("initializing local authentication: %v", err)
	}
	h, err := newHubWithLocalAuth(t.TempDir(), store)
	if err != nil {
		t.Fatalf("newHub with local authentication: %v", err)
	}
	defer h.Close()

	response, err := http.Get(serveHub(t, h) + "/auth/login")
	if err != nil {
		t.Fatalf("requesting the login shell: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading the login shell: %v", err)
	}
	if response.StatusCode != http.StatusOK || !strings.Contains(string(body), "assets/") {
		t.Fatalf("login shell status = %d, body = %q", response.StatusCode, body)
	}
}

func TestHubRefusesToStartWithOIDCAndNoAllowlist(t *testing.T) {
	enableOIDC(t)
	t.Setenv(hubauth.EnvAllowedSubjects, "")
	t.Setenv(hubauth.EnvAllowedEmails, "")

	h, err := newHub(t.TempDir())
	if err == nil {
		h.Close()
		t.Fatal("the hub started with OIDC enabled and no allowlist")
	}
	for _, name := range []string{hubauth.EnvAllowedSubjects, hubauth.EnvAllowedEmails} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("startup error %q does not name %s", err, name)
		}
	}
}

func TestHubRefusesToStartWithAMalformedAllowlist(t *testing.T) {
	enableOIDC(t)
	t.Setenv(hubauth.EnvAllowedEmails, "@example.com")
	if h, err := newHub(t.TempDir()); err == nil {
		h.Close()
		t.Fatal("the hub started with a domain wildcard in the allowlist")
	}
}

// browserTo returns a cookie-keeping client that resolves the fake redirect
// host to the real test hub, so the callback travels the production handler.
func browserTo(t *testing.T, baseURL string) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookie jar: %v", err)
	}
	addr := strings.TrimPrefix(baseURL, "http://")
	return &http.Client{
		Jar: jar,
		Transport: &http.Transport{DialContext: func(ctx context.Context, network, host string) (net.Conn, error) {
			if strings.HasPrefix(host, "hub.example.invalid") {
				host = addr
			}
			return (&net.Dialer{}).DialContext(ctx, network, host)
		}},
	}
}

func oidcSignIn(t *testing.T, client *http.Client) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, "http://hub.example.invalid/auth/oidc/login", nil)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Accept", "text/html")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("signing in: %v", err)
	}
	return resp
}

func TestHubWiringDeniesAnOIDCIdentityOffTheAllowlistAndAdmitsOneOnIt(t *testing.T) {
	provider := enableOIDC(t)
	t.Setenv(hubauth.EnvAllowedSubjects, "somebody-else")
	t.Setenv(hubauth.EnvAllowedEmails, "")

	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()
	client := browserTo(t, serveHub(t, h))

	denied := oidcSignIn(t, client)
	denied.Body.Close()
	if denied.StatusCode != http.StatusForbidden {
		t.Fatalf("off-list identity got %d through the hub, want 403", denied.StatusCode)
	}
	for _, c := range client.Jar.Cookies(mustParseURL(t, "http://hub.example.invalid/")) {
		if c.Name == "bitacora_session" {
			t.Fatal("a denied sign-in left a session cookie in the browser")
		}
	}
	me, err := client.Get("http://hub.example.invalid/v1/hosts")
	if err != nil {
		t.Fatalf("requesting hosts: %v", err)
	}
	me.Body.Close()
	if me.StatusCode == http.StatusOK {
		t.Fatal("an off-list identity reached /v1/hosts")
	}

	// The same flow with the subject on the list succeeds.
	t.Setenv(hubauth.EnvAllowedSubjects, provider.Subject)
	h2, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h2.Close()
	client = browserTo(t, serveHub(t, h2))
	ok := oidcSignIn(t, client)
	ok.Body.Close()
	if ok.StatusCode != http.StatusOK {
		t.Fatalf("listed identity got %d through the hub, want 200", ok.StatusCode)
	}
	hosts, err := client.Get("http://hub.example.invalid/v1/hosts")
	if err != nil {
		t.Fatalf("requesting hosts: %v", err)
	}
	hosts.Body.Close()
	if hosts.StatusCode != http.StatusOK {
		t.Fatalf("listed identity got %d from /v1/hosts, want 200", hosts.StatusCode)
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parsing %q: %v", raw, err)
	}
	return u
}
