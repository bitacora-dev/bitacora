package websecurity

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestClientIP(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tt := range []struct{ name, remote, forwarded, cloudflare, want string }{
		{"untrusted ignores spoofed headers", "192.0.2.1:80", "203.0.113.1", "198.51.100.4", "192.0.2.1"},
		{"trusted uses first forwarded client", "10.1.2.3:80", "203.0.113.1, 10.1.2.3", "", "203.0.113.1"},
		{"trusted cloudflare header wins", "10.1.2.3:80", "203.0.113.1", "198.51.100.4", "198.51.100.4"},
		{"ipv6 peer strips port", "[2001:db8::1]:443", "", "", "2001:db8::1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://hub/", nil)
			r.RemoteAddr = tt.remote
			r.Header.Set("X-Forwarded-For", tt.forwarded)
			r.Header.Set("CF-Connecting-IP", tt.cloudflare)
			if got := ClientIP(r, trusted).String(); got != tt.want {
				t.Fatalf("ClientIP() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestMiddlewareOriginAndBearerRules(t *testing.T) {
	for _, tt := range []struct {
		name, origin, authorization string
		want                        int
	}{
		{"rejects cross origin session mutation", "https://evil.example", "", http.StatusForbidden},
		{"allows same origin session mutation", "https://hub", "", http.StatusNoContent},
		{"rejects missing origin session mutation", "", "", http.StatusForbidden},
		{"allows bearer request without origin", "", "Bearer device-token", http.StatusNoContent},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), Config{}, func(*http.Request) bool { return true })
			r := httptest.NewRequest(http.MethodPost, "http://hub/v1/hosts", nil)
			r.Host = "hub"
			r.Header.Set("Origin", tt.origin)
			r.Header.Set("Authorization", tt.authorization)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d", w.Code, tt.want)
			}
		})
	}
}

func TestMiddlewareRateLimitAndSecurityHeaders(t *testing.T) {
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), Config{LoginRate: 1, LoginBurst: 1, PairRate: 1, PairBurst: 1}, nil)
	request := func() *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "https://hub/auth/local/login", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if got := request(); got.Code != http.StatusNoContent || got.Header().Get("Strict-Transport-Security") == "" {
		t.Fatalf("first login status/HSTS = %d/%q", got.Code, got.Header().Get("Strict-Transport-Security"))
	}
	if got := request(); got.Code != http.StatusTooManyRequests || got.Header().Get("Retry-After") == "" {
		t.Fatalf("limited login status/retry = %d/%q", got.Code, got.Header().Get("Retry-After"))
	}
}

// The ADR-0025 setup steps take a secret without a session, so they share the
// login budget instead of getting an unthrottled path of their own.
func TestMiddlewareRateLimitsTheSetupSteps(t *testing.T) {
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), Config{LoginRate: 1, LoginBurst: 1, PairRate: 1, PairBurst: 1}, nil)
	for _, path := range []string{"/auth/setup/begin", "/auth/setup/complete"} {
		t.Run(path, func(t *testing.T) {
			request := func() int {
				r := httptest.NewRequest(http.MethodPost, "https://hub"+path, nil)
				r.RemoteAddr = "192.0.2.10:1234"
				if path == "/auth/setup/complete" {
					r.RemoteAddr = "192.0.2.11:1234"
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				return w.Code
			}
			if got := request(); got != http.StatusNoContent {
				t.Fatalf("first request = %d", got)
			}
			if got := request(); got != http.StatusTooManyRequests {
				t.Fatalf("second request = %d, want 429", got)
			}
		})
	}
}

// ADR-0032: the agent kit routes are unauthenticated downloads, so they carry
// a per-address budget like the other unauthenticated routes. It is keyed on
// the client address, and other routes never spend it.
func TestMiddlewareBudgetsTheAgentKitRoutesPerAddress(t *testing.T) {
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), Config{AgentKitRate: 1.0 / 60, AgentKitBurst: 3}, nil)
	request := func(method, path, remote string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "https://hub"+path, nil)
		r.RemoteAddr = remote
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	for _, path := range []string{"/v1/agent/install.sh", "/v1/agent/linux-amd64.tar.gz.sha256", "/v1/agent/linux-amd64.tar.gz"} {
		if got := request(http.MethodGet, path, "192.0.2.20:1000"); got.Code != http.StatusNoContent {
			t.Fatalf("GET %s within budget = %d", path, got.Code)
		}
	}
	got := request(http.MethodHead, "/v1/agent/linux-amd64.tar.gz", "192.0.2.20:2000")
	if got.Code != http.StatusTooManyRequests || got.Header().Get("Retry-After") == "" {
		t.Fatalf("request over budget = %d (Retry-After %q), want 429 with Retry-After", got.Code, got.Header().Get("Retry-After"))
	}
	if got := request(http.MethodGet, "/v1/agent/install.sh", "192.0.2.21:1000"); got.Code != http.StatusNoContent {
		t.Fatalf("another address = %d, want its own budget", got.Code)
	}
	if got := request(http.MethodGet, "/v1/auth/session", "192.0.2.20:1000"); got.Code != http.StatusNoContent {
		t.Fatalf("unrelated route from the limited address = %d, want it unaffected", got.Code)
	}
}

func TestConfigFromEnvReadsTheAgentKitBudget(t *testing.T) {
	t.Setenv("BITACORA_AGENT_KIT_RATE_PER_MINUTE", "6")
	t.Setenv("BITACORA_AGENT_KIT_RATE_BURST", "4")
	cfg, err := ConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AgentKitRate != 0.1 || cfg.AgentKitBurst != 4 {
		t.Fatalf("agent kit budget = %v/%d, want 0.1/s and 4", cfg.AgentKitRate, cfg.AgentKitBurst)
	}
	t.Setenv("BITACORA_AGENT_KIT_RATE_BURST", "0")
	if _, err := ConfigFromEnv(); err == nil {
		t.Fatal("a zero burst was accepted")
	}
}
