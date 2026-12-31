package hubauth_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
	"github.com/bitacora-dev/bitacora/internal/hubauth/oidctest"
)

func oidcConfigFor(t *testing.T, provider *oidctest.Provider, allow hubauth.Allowlist) hubauth.Config {
	t.Helper()
	return hubauth.Config{
		Issuer:      provider.Issuer(),
		ClientID:    testClientID,
		RedirectURL: "http://hub.example.invalid/auth/callback",
		Allowlist:   allow,
	}
}

func TestOIDCWithoutAnAllowlistRefusesToStart(t *testing.T) {
	provider, err := oidctest.New(testClientID)
	if err != nil {
		t.Fatalf("starting fake provider: %v", err)
	}
	defer provider.Close()

	_, err = hubauth.New(context.Background(), oidcConfigFor(t, provider, hubauth.Allowlist{}))
	if err == nil {
		t.Fatal("OIDC started with an empty allowlist: any provider account would be an operator")
	}
	for _, name := range []string{hubauth.EnvAllowedSubjects, hubauth.EnvAllowedEmails} {
		if !strings.Contains(err.Error(), name) {
			t.Fatalf("error %q does not name %s", err, name)
		}
	}
	_, err = hubauth.NewBoundary(context.Background(), oidcConfigFor(t, provider, hubauth.Allowlist{}), hubauth.NewLocalStore(t.TempDir()+"/a.json", t.TempDir()+"/a.key"))
	if err == nil {
		t.Fatal("NewBoundary started OIDC with an empty allowlist")
	}
}

// signInStatus runs a full login and reports the final status, the body, and
// whether the browser ended up with a working session.
func (h *testHub) signInStatus(t *testing.T) (status int, body string, session bool) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, h.server.URL+"/auth/login", nil)
	if err != nil {
		t.Fatalf("building login request: %v", err)
	}
	req.Header.Set("Accept", "text/html")
	resp, err := h.browser.Do(req)
	if err != nil {
		t.Fatalf("signing in: %v", err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	check, err := http.NewRequest(http.MethodGet, h.server.URL+"/", nil)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	after, err := h.direct.Do(check)
	if err != nil {
		t.Fatalf("requesting the guarded page: %v", err)
	}
	after.Body.Close()
	return resp.StatusCode, string(raw), after.StatusCode == http.StatusOK
}

func TestCallbackRefusesAnIdentityNotOnTheAllowlist(t *testing.T) {
	hub := newTestHubWith(t, mustAllowlist(t, []string{"someone-else"}, nil), nil)

	status, body, session := hub.signInStatus(t)
	if status != http.StatusForbidden {
		t.Fatalf("unlisted identity got %d, want 403", status)
	}
	if session {
		t.Fatal("an unlisted identity ended up with a working session")
	}
	for _, leak := range []string{"someone-else", "allowlist", "BITACORA_OIDC"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(leak)) {
			t.Fatalf("the denial page discloses %q: %s", leak, body)
		}
	}
	for _, c := range hub.browser.Jar.Cookies(mustURL(t, hub.server.URL)) {
		if c.Name == "bitacora_session" {
			t.Fatal("a denied sign-in set a session cookie")
		}
	}
}

func TestCallbackAcceptsAnIdentityOnTheSubjectAllowlist(t *testing.T) {
	hub := newTestHubWith(t, mustAllowlist(t, []string{"test-subject"}, nil), nil)
	status, _, session := hub.signInStatus(t)
	if status != http.StatusOK || !session {
		t.Fatalf("listed subject got status %d, session %v", status, session)
	}
}

func TestEmailEntryMatchesOnlyAVerifiedEmailCaseInsensitively(t *testing.T) {
	allow := mustAllowlist(t, nil, []string{" Operator@Example.test "})
	cases := []struct {
		name     string
		email    string
		verified any
		want     bool
	}{
		{"verified, different case", "OPERATOR@example.TEST", true, true},
		{"unverified", "operator@example.test", false, false},
		{"claim absent", "operator@example.test", nil, false},
		{"claim is a string", "operator@example.test", "true", false},
		{"verified, other address", "other@example.test", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			hub := newTestHubWith(t, allow, func(p *oidctest.Provider) {
				p.Subject = "unlisted-subject"
				p.Email = tc.email
				p.EmailVerified = tc.verified
			})
			_, _, session := hub.signInStatus(t)
			if session != tc.want {
				t.Fatalf("session = %v, want %v", session, tc.want)
			}
		})
	}
}

func TestAnExistingSessionLosesAccessWhenRemovedFromTheAllowlist(t *testing.T) {
	hub := newTestHub(t)
	if _, _, session := hub.signInStatus(t); !session {
		t.Fatal("setup: listed identity could not sign in")
	}

	hub.auth.SetAllowlist(mustAllowlist(t, []string{"someone-else"}, nil))

	req, _ := http.NewRequest(http.MethodGet, hub.server.URL+"/", nil)
	resp, err := hub.direct.Do(req)
	if err != nil {
		t.Fatalf("requesting the guarded page: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("removed identity still got %d, want 401", resp.StatusCode)
	}
	me, err := hub.direct.Get(hub.server.URL + "/auth/me")
	if err != nil {
		t.Fatalf("requesting /auth/me: %v", err)
	}
	me.Body.Close()
	if me.StatusCode != http.StatusUnauthorized {
		t.Fatalf("/auth/me for a removed identity returned %d, want 401", me.StatusCode)
	}
}

func TestNewAllowlistRejectsMalformedEntries(t *testing.T) {
	for name, tc := range map[string]struct{ subjects, emails []string }{
		"empty subject":      {subjects: []string{"a", " "}},
		"wildcard subject":   {subjects: []string{"*"}},
		"partial wildcard":   {subjects: []string{"abc*"}},
		"subject whitespace": {subjects: []string{"a b"}},
		"empty email":        {emails: []string{""}},
		"domain entry":       {emails: []string{"@example.com"}},
		"wildcard email":     {emails: []string{"*@example.com"}},
		"no at":              {emails: []string{"person"}},
		"two ats":            {emails: []string{"a@b@example.com"}},
		"no domain dot":      {emails: []string{"a@localhost"}},
		"angle brackets":     {emails: []string{"Name <a@example.com>"}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := hubauth.NewAllowlist(tc.subjects, tc.emails); err == nil {
				t.Fatal("malformed allowlist was accepted")
			}
		})
	}
}

func TestAllowlistDeniesByDefault(t *testing.T) {
	list := mustAllowlist(t, []string{"sub-1"}, []string{"a@example.com"})
	for name, tc := range map[string]struct {
		sub, email string
		verified   bool
		want       bool
	}{
		"subject":               {"sub-1", "", false, true},
		"subject is case-bound": {"SUB-1", "", false, false},
		"empty subject":         {"", "", false, false},
		"verified email":        {"x", "A@Example.com", true, true},
		"padded email":          {"x", " a@example.com ", true, false},
		"unverified email":      {"x", "a@example.com", false, false},
		"empty everything":      {"", "", true, false},
	} {
		if got := list.Allows(tc.sub, tc.email, tc.verified); got != tc.want {
			t.Errorf("%s: Allows = %v, want %v", name, got, tc.want)
		}
	}
	if !(hubauth.Allowlist{}).Empty() || (hubauth.Allowlist{}).Allows("x", "a@example.com", true) {
		t.Fatal("the zero Allowlist must allow nobody")
	}
}

func TestConfigFromEnvReadsAndValidatesTheAllowlist(t *testing.T) {
	t.Setenv(hubauth.EnvAllowedSubjects, "sub-1, sub-2")
	t.Setenv(hubauth.EnvAllowedEmails, "A@example.com")
	cfg, err := hubauth.ConfigFromEnv()
	if err != nil {
		t.Fatalf("ConfigFromEnv: %v", err)
	}
	if !cfg.Allowlist.Allows("sub-2", "", false) || !cfg.Allowlist.Allows("x", "a@example.com", true) {
		t.Fatal("env allowlist entries were not loaded")
	}

	for _, bad := range []string{"a,,b", "*", ","} {
		t.Setenv(hubauth.EnvAllowedSubjects, bad)
		t.Setenv(hubauth.EnvAllowedEmails, "")
		if _, err := hubauth.ConfigFromEnv(); err == nil {
			t.Fatalf("ConfigFromEnv accepted malformed subjects %q", bad)
		}
	}
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("parsing %q: %v", raw, err)
	}
	return u
}

func TestEmailMatchingIsASCIIOnly(t *testing.T) {
	list := mustAllowlist(t, nil, []string{"ankit@example.com", "ilya@example.com"})
	for name, email := range map[string]string{
		"kelvin sign":      "anKit@example.com",
		"dotted capital I": "İlya@example.com",
		"trailing nbsp":    "ankit@example.com ",
		"leading nbsp":     " ankit@example.com",
		"trailing space":   "ankit@example.com ",
		"leading tab":      "\tankit@example.com",
		"control char":     "ankit@example.com\x00",
	} {
		if list.Allows("x", email, true) {
			t.Errorf("%s: claim %q matched an entry", name, email)
		}
	}
	if !list.Allows("x", "ANKIT@Example.COM", true) {
		t.Error("plain ASCII case folding stopped working")
	}
	for name, entry := range map[string]string{
		"kelvin":           "anKit@example.com",
		"non-ascii domain": "a@exämple.com",
		"control":          "a\x01@example.com",
	} {
		if _, err := hubauth.NewAllowlist(nil, []string{entry}); err == nil {
			t.Errorf("%s: non-ASCII entry %q was accepted", name, entry)
		}
	}
}

func TestMalformedEmailClaimsDoNotBlockASubjectMatch(t *testing.T) {
	allow := mustAllowlist(t, []string{"test-subject"}, nil)
	for name, tweak := range map[string]func(*oidctest.Provider){
		"email_verified as string": func(p *oidctest.Provider) { p.EmailVerified = "true" },
		"email_verified as number": func(p *oidctest.Provider) { p.EmailVerified = 1 },
		"email as number":          func(p *oidctest.Provider) { p.Email = "" },
		"name as object":           func(p *oidctest.Provider) { p.RawName = map[string]any{"a": 1} },
		"name as number":           func(p *oidctest.Provider) { p.RawName = 7 },
	} {
		t.Run(name, func(t *testing.T) {
			hub := newTestHubWith(t, allow, tweak)
			status, _, session := hub.signInStatus(t)
			if status != http.StatusOK || !session {
				t.Fatalf("listed subject got status %d, session %v", status, session)
			}
		})
	}
}

func TestMalformedNameBecomesEmpty(t *testing.T) {
	hub := newTestHubWith(t, mustAllowlist(t, []string{"test-subject"}, nil), func(p *oidctest.Provider) { p.RawName = 7 })
	hub.signInStatus(t)
	resp, err := hub.browser.Get(hub.server.URL + "/auth/me")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var id hubauth.Identity
	if err := json.NewDecoder(resp.Body).Decode(&id); err != nil || id.Name != "" {
		t.Fatalf("identity = %+v, err %v; want an empty name", id, err)
	}
}

func TestMalformedEmailVerifiedNeverMatchesAnEmailEntry(t *testing.T) {
	hub := newTestHubWith(t, mustAllowlist(t, nil, []string{"operator@example.test"}), func(p *oidctest.Provider) {
		p.Subject = "unlisted"
		p.EmailVerified = "true"
	})
	if _, _, session := hub.signInStatus(t); session {
		t.Fatal("a string email_verified matched an email entry")
	}
}

func TestEmptyOrBlankSubjectGetsNoSessionEvenWithAListedVerifiedEmail(t *testing.T) {
	for _, subject := range []string{"", "   "} {
		hub := newTestHubWith(t, mustAllowlist(t, nil, []string{"operator@example.test"}), func(p *oidctest.Provider) {
			p.Subject = subject
		})
		status, _, session := hub.signInStatus(t)
		if status == http.StatusOK || session {
			t.Fatalf("subject %q: status %d, session %v; want a denial", subject, status, session)
		}
	}
}

// at returns a cookie-keeping client whose requests reach the hub as coming
// from addr (the test hub trusts loopback and reads CF-Connecting-IP).
func (h *testHub) at(t *testing.T, addr string, follow bool) *http.Client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	c := &http.Client{Jar: jar, Transport: headerTransport{addr: addr}}
	if !follow {
		c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	}
	return c
}

type headerTransport struct{ addr string }

func (h headerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("CF-Connecting-IP", h.addr)
	return http.DefaultTransport.RoundTrip(r)
}

func startLoginAs(t *testing.T, h *testHub, c *http.Client) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, h.server.URL+"/auth/oidc/login", nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp
}

func TestOneAddressCannotExhaustAnotherAddressesLogins(t *testing.T) {
	hub := newTestHub(t)
	hub.auth.SetPendingLimitsForTest(100, 3)
	attacker := hub.at(t, "198.51.100.9", false)
	for i := 0; i < 3; i++ {
		if r := startLoginAs(t, hub, attacker); r.StatusCode != http.StatusFound {
			t.Fatalf("attacker login %d got %d, want 302", i, r.StatusCode)
		}
	}
	r := startLoginAs(t, hub, attacker)
	if r.StatusCode != http.StatusTooManyRequests || r.Header.Get("Retry-After") == "" {
		t.Fatalf("attacker past its share got %d (Retry-After %q), want 429 with Retry-After", r.StatusCode, r.Header.Get("Retry-After"))
	}
	if r := startLoginAs(t, hub, hub.at(t, "203.0.113.5", false)); r.StatusCode != http.StatusFound {
		t.Fatalf("another address got %d while the attacker was throttled, want 302", r.StatusCode)
	}
}

func TestInFlightLoginCompletesAfterAFloodFromAnotherAddress(t *testing.T) {
	hub := newTestHub(t)
	hub.auth.SetPendingLimitsForTest(8, 3)

	victim := hub.at(t, "203.0.113.5", true)
	req, _ := http.NewRequest(http.MethodGet, hub.server.URL+"/auth/oidc/login", nil)
	req.Header.Set("Accept", "text/html")
	// Hold the victim's login at the provider redirect, then flood.
	step := hub.at(t, "203.0.113.5", false)
	step.Jar = victim.Jar
	resp, err := step.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("victim login start got %d", resp.StatusCode)
	}
	location := resp.Header.Get("Location")

	attacker := hub.at(t, "198.51.100.9", false)
	for i := 0; i < 50; i++ {
		startLoginAs(t, hub, attacker)
	}

	done, err := victim.Get(location)
	if err != nil {
		t.Fatal(err)
	}
	done.Body.Close()
	if done.StatusCode != http.StatusOK {
		t.Fatalf("victim's in-flight login ended with %d after a flood from another address, want 200", done.StatusCode)
	}
	if r := startLoginAs(t, hub, hub.at(t, "203.0.113.6", false)); r.StatusCode != http.StatusFound {
		t.Fatalf("a new login after the flood got %d, want 302", r.StatusCode)
	}
}

// When the shared backstop fills, the oldest pending login is evicted rather
// than new ones refused: a single burst cannot lock everybody out for the TTL.
func TestGlobalBackstopEvictsTheOldestInsteadOfRefusing(t *testing.T) {
	hub := newTestHub(t)
	hub.auth.SetPendingLimitsForTest(3, 3)
	var last *http.Response
	for i, addr := range []string{"198.51.100.1", "198.51.100.2", "198.51.100.3", "198.51.100.4"} {
		last = startLoginAs(t, hub, hub.at(t, addr, false))
		if last.StatusCode != http.StatusFound {
			t.Fatalf("login %d got %d, want 302 (evict, not refuse)", i, last.StatusCode)
		}
	}
}

func TestIPv6SourcesAreGroupedByTheirSlash64(t *testing.T) {
	hub := newTestHub(t)
	hub.auth.SetPendingLimitsForTest(1000, 10)
	for i := 0; i < 10; i++ {
		addr := fmt.Sprintf("2001:db8:1:2::%x", i+1)
		if r := startLoginAs(t, hub, hub.at(t, addr, false)); r.StatusCode != http.StatusFound {
			t.Fatalf("login %d from %s got %d, want 302", i, addr, r.StatusCode)
		}
	}
	r := startLoginAs(t, hub, hub.at(t, "2001:db8:1:2:ffff::1", false))
	if r.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("11th address inside one /64 got %d, want 429", r.StatusCode)
	}
	if r := startLoginAs(t, hub, hub.at(t, "2001:db8:1:3::1", false)); r.StatusCode != http.StatusFound {
		t.Fatalf("a different /64 got %d, want 302", r.StatusCode)
	}
	// IPv4 stays per address.
	if r := startLoginAs(t, hub, hub.at(t, "198.51.100.1", false)); r.StatusCode != http.StatusFound {
		t.Fatalf("an IPv4 client got %d, want 302", r.StatusCode)
	}
}

// At the backstop the heaviest source pays: a flood evicts its own entries and
// a light source's in-flight login survives to completion.
func TestBackstopEvictsFromTheHeaviestSourceNotTheOldestLoginOverall(t *testing.T) {
	hub := newTestHub(t)
	hub.auth.SetPendingLimitsForTest(5, 10)

	victim := hub.at(t, "203.0.113.5", true)
	step := hub.at(t, "203.0.113.5", false)
	step.Jar = victim.Jar
	req, _ := http.NewRequest(http.MethodGet, hub.server.URL+"/auth/oidc/login", nil)
	resp, err := step.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	location := resp.Header.Get("Location")

	attacker := hub.at(t, "198.51.100.9", false)
	for i := 0; i < 8; i++ {
		if r := startLoginAs(t, hub, attacker); r.StatusCode != http.StatusFound {
			t.Fatalf("attacker login %d got %d, want 302", i, r.StatusCode)
		}
	}
	done, err := victim.Get(location)
	if err != nil {
		t.Fatal(err)
	}
	done.Body.Close()
	if done.StatusCode != http.StatusOK {
		t.Fatalf("the light source's login ended with %d after the backstop filled, want 200", done.StatusCode)
	}
}

func TestUnverifiedEmailCannotGrantOrRetainSession(t *testing.T) {
	emailOnly := mustAllowlist(t, nil, []string{"operator@example.test"})
	tweak := func(p *oidctest.Provider) { p.EmailVerified = false }
	t.Run("email alone cannot grant", func(t *testing.T) {
		hub := newTestHubWith(t, emailOnly, tweak)
		_, _, session := hub.signInStatus(t)
		if session {
			t.Fatal("unverified email granted a session")
		}
	})
	t.Run("removing subject revokes session", func(t *testing.T) {
		hub := newTestHubWith(t, mustAllowlist(t, []string{"test-subject"}, nil), tweak)
		_, _, session := hub.signInStatus(t)
		if !session {
			t.Fatal("allowlisted subject did not get a session")
		}
		hub.auth.SetAllowlist(emailOnly)
		resp, err := hub.direct.Get(hub.server.URL + "/auth/me")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("got %d, want revoked session", resp.StatusCode)
		}
	})
}
