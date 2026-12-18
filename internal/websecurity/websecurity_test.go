package websecurity

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"time"

	"golang.org/x/time/rate"
	"sync"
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
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), Config{LoginRate: 1, LoginBurst: 1, PairRate: 1, PairBurst: 1, now: frozenClock}, nil)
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
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), Config{LoginRate: 1, LoginBurst: 1, PairRate: 1, PairBurst: 1, now: frozenClock}, nil)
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
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), Config{AgentKitRate: 1.0 / 60, AgentKitBurst: 3, now: frozenClock}, nil)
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

func TestClientIPIgnoresSpoofedLeftmostForwardedEntries(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tt := range []struct{ name, remote, forwarded, want string }{
		// A proxy that appends the peer it saw: the client forged the left entry.
		{"forged leftmost entry", "10.1.2.3:80", "1.1.1.1, 203.0.113.9", "203.0.113.9"},
		{"multi-hop chain of trusted proxies", "10.1.2.3:80", "1.1.1.1, 203.0.113.9, 10.9.9.9", "203.0.113.9"},
		{"every hop trusted falls back to the peer", "10.1.2.3:80", "10.4.4.4, 10.5.5.5", "10.1.2.3"},
		{"garbage nearest entry is not skipped", "10.1.2.3:80", "1.1.1.1, not-an-ip", "10.1.2.3"},
		{"untrusted peer ignores the header", "192.0.2.1:80", "1.1.1.1, 203.0.113.9", "192.0.2.1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://hub/", nil)
			r.RemoteAddr = tt.remote
			r.Header.Set("X-Forwarded-For", tt.forwarded)
			if got := ClientIP(r, trusted).String(); got != tt.want {
				t.Fatalf("ClientIP() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestThrottleKeyIsEmptyForAnAddressThatIsAlmostCertainlyAProxy(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tt := range []struct {
		name    string
		trusted []netip.Prefix
		remote  string
		want    string
	}{
		{"no trusted proxies, loopback peer", nil, "127.0.0.1:1", ""},
		{"no trusted proxies, private peer", nil, "192.168.1.5:1", ""},
		{"no trusted proxies, link-local peer", nil, "169.254.1.1:1", ""},
		{"no trusted proxies, ipv6 unique-local peer", nil, "[fd00::1]:1", ""},
		{"no trusted proxies, public peer", nil, "203.0.113.7:1", "203.0.113.7"},
		{"trusted proxies configured, resolved client", trusted, "10.1.2.3:1", "203.0.113.7"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = ClientThrottleKey(r)
			}), Config{TrustedProxies: tt.trusted}, nil)
			r := httptest.NewRequest(http.MethodGet, "http://hub/v1/ingest", nil)
			r.RemoteAddr = tt.remote
			r.Header.Set("X-Forwarded-For", "203.0.113.7")
			h.ServeHTTP(httptest.NewRecorder(), r)
			if got != tt.want {
				t.Fatalf("ClientThrottleKey() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestClientIPJoinsEveryForwardedForHeaderLine(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tt := range []struct {
		name  string
		lines []string
		want  string
	}{
		{"client line then proxy line", []string{"6.6.6.6", "203.0.113.9"}, "203.0.113.9"},
		{"three lines", []string{"6.6.6.6", "7.7.7.7", "203.0.113.9"}, "203.0.113.9"},
		{"garbage first line", []string{"garbage", "203.0.113.9"}, "203.0.113.9"},
		{"trusted hop on the last line", []string{"6.6.6.6", "203.0.113.9", "10.9.9.9"}, "203.0.113.9"},
		{"entries with ports", []string{"6.6.6.6", "203.0.113.9:5555"}, "203.0.113.9"},
		{"ipv6 entry with a port", []string{"6.6.6.6", "[2001:db8::7]:443"}, "2001:db8::7"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "http://hub/", nil)
			r.RemoteAddr = "10.1.2.3:80"
			for _, line := range tt.lines {
				r.Header.Add("X-Forwarded-For", line)
			}
			if got := ClientIP(r, trusted).String(); got != tt.want {
				t.Fatalf("ClientIP() = %s, want %s", got, tt.want)
			}
		})
	}
}

func TestThrottleKeyIsEmptyWheneverTheResolvedAddressCouldBeSharedWithVictims(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tt := range []struct {
		name      string
		remote    string
		forwarded []string
		want      string
	}{
		{"trusted proxy, every hop trusted", "10.1.2.3:1", []string{"10.4.4.4, 10.5.5.5"}, ""},
		{"trusted proxy, no forwarded header", "10.1.2.3:1", nil, ""},
		{"trusted proxy, garbage forwarded entry", "10.1.2.3:1", []string{"1.1.1.1, nonsense"}, ""},
		{"trusted proxy, entry with a port", "10.1.2.3:1", []string{"203.0.113.9:5555"}, "203.0.113.9"},
		{"unix socket peer", "@", nil, ""},
		{"untrusted public peer", "198.51.100.8:1", []string{"203.0.113.9"}, "198.51.100.8"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = ClientThrottleKey(r)
			}), Config{TrustedProxies: trusted}, nil)
			r := httptest.NewRequest(http.MethodGet, "http://hub/v1/ingest", nil)
			r.RemoteAddr = tt.remote
			for _, line := range tt.forwarded {
				r.Header.Add("X-Forwarded-For", line)
			}
			h.ServeHTTP(httptest.NewRecorder(), r)
			if got != tt.want {
				t.Fatalf("ClientThrottleKey() = %q, want %q", got, tt.want)
			}
		})
	}
	t.Run("unix socket peer, no trusted proxies", func(t *testing.T) {
		var got = "unset"
		h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { got = ClientThrottleKey(r) }), Config{}, nil)
		r := httptest.NewRequest(http.MethodGet, "http://hub/v1/ingest", nil)
		r.RemoteAddr = "@"
		h.ServeHTTP(httptest.NewRecorder(), r)
		if got != "" {
			t.Fatalf("ClientThrottleKey() = %q, want empty", got)
		}
	})
}

func TestPerIPLimiter_PrunesIdleEntries(t *testing.T) {
	l := newPerIPLimiter(rate.Limit(1), 2)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5000; i++ {
		ip := netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)})
		l.allow(ip, now)
	}
	// Long after every bucket has refilled, a new arrival must reclaim them.
	later := now.Add(time.Hour)
	l.allow(netip.MustParseAddr("192.0.2.1"), later)
	l.mu.Lock()
	n := len(l.limiters)
	l.mu.Unlock()
	if n > 10 {
		t.Fatalf("idle limiters were not pruned: %d entries remain", n)
	}
}

func TestPerIPLimiter_FullTableStillLimitsNewClients(t *testing.T) {
	l := newPerIPLimiter(rate.Limit(0.001), 1)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < maxTrackedIPs+500; i++ {
		l.allow(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), now)
	}
	if n := len(l.limiters); n > maxTrackedIPs {
		t.Fatalf("limiter table grew past its cap: %d > %d", n, maxTrackedIPs)
	}
	late := netip.MustParseAddr("192.0.2.77")
	if ok, _ := l.allow(late, now); !ok {
		t.Fatal("first request of a new client must pass its burst")
	}
	if ok, _ := l.allow(late, now); ok {
		t.Fatal("a full table must not leave new clients unlimited (fail-open)")
	}
}

func TestPerIPLimiter_FullTableCostIsNotLinear(t *testing.T) {
	l := newPerIPLimiter(rate.Limit(0.001), 1)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < maxTrackedIPs; i++ {
		l.allow(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}), now)
	}
	start := time.Now()
	for i := 0; i < 50_000; i++ {
		l.allow(netip.AddrFrom4([4]byte{172, byte(i >> 16), byte(i >> 8), byte(i)}), now)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("50k requests against a full table took %s: per-request cost is not O(1)", d)
	}
}

func TestPerIPLimiter_IPv6SharesOneBucketPerSlash64(t *testing.T) {
	l := newPerIPLimiter(rate.Limit(0.001), 1)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if ok, _ := l.allow(netip.MustParseAddr("2001:db8:1:2::1"), now); !ok {
		t.Fatal("first request must pass")
	}
	if ok, _ := l.allow(netip.MustParseAddr("2001:db8:1:2:ffff::9"), now); ok {
		t.Fatal("addresses in one /64 must share a bucket")
	}
}

// frozenClock stops the Middleware's budgets: nothing is refilled, so a test
// asserting a 429 does not depend on how fast the machine runs it.
func frozenClock() time.Time { return time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC) }

// The Middleware's budgets refill on its clock and not before, which is what
// makes freezing it in the other tests meaningful.
func TestMiddlewareBudgetRefillsOnItsClock(t *testing.T) {
	var mu sync.Mutex
	now := frozenClock()
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	h := Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }), Config{LoginRate: 1, LoginBurst: 1, now: clock}, nil)
	request := func() int {
		r := httptest.NewRequest(http.MethodPost, "https://hub/auth/local/login", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Code
	}
	if got := request(); got != http.StatusNoContent {
		t.Fatalf("first login = %d", got)
	}
	if got := request(); got != http.StatusTooManyRequests {
		t.Fatalf("second login = %d, want 429", got)
	}
	mu.Lock()
	now = now.Add(time.Second)
	mu.Unlock()
	if got := request(); got != http.StatusNoContent {
		t.Fatalf("after one refill interval = %d, want it let through: the budget does not read its clock", got)
	}
}
