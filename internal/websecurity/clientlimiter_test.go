package websecurity

import (
	"bytes"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

func TestClientLimiterEvictsInsteadOfResettingWhenFull(t *testing.T) {
	l := NewClientLimiter("test", rate.Limit(0.001), 1)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	victim := "203.0.113.7"
	l.Allow(victim, now)
	if ok, _ := l.Allow(victim, now); ok {
		t.Fatal("setup: the victim should be out of budget")
	}
	// The attacker floods, but keeps the victim hot like any active source.
	for i := 0; i < maxTrackedIPs+1000; i++ {
		l.Allow(netip.AddrFrom4([4]byte{10, byte(i >> 16), byte(i >> 8), byte(i)}).String(), now)
		if i%1000 == 0 {
			l.Allow(victim, now)
		}
	}
	if ok, _ := l.Allow(victim, now); ok {
		t.Fatal("a full table erased an active source's budget")
	}
	if got := l.Evictions(); got == 0 {
		t.Fatal("saturation left no trace: Evictions() = 0")
	}
}

func TestClientLimiterGroupsIPv6BySlash64(t *testing.T) {
	l := NewClientLimiter("test", rate.Limit(0.001), 1)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if ok, _ := l.Allow("2001:db8:1:2::1", now); !ok {
		t.Fatal("first request must pass")
	}
	if ok, _ := l.Allow("2001:db8:1:2:ffff::9", now); ok {
		t.Fatal("addresses in one /64 must share a bucket")
	}
}

func captureLogs(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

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

func serve(h http.Handler, remote string, headers map[string]string) {
	r := httptest.NewRequest(http.MethodGet, "http://hub/v1/ingest", nil)
	r.RemoteAddr = remote
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	h.ServeHTTP(httptest.NewRecorder(), r)
}

func TestMiddlewareWarnsOnceWhenForwardedRequestsArriveWithoutTrustedProxies(t *testing.T) {
	logs := captureLogs(t)
	h := Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), Config{}, nil)

	serve(h, "172.18.0.2:1", nil)
	if strings.Contains(logs.String(), "BITACORA_TRUSTED_PROXY_CIDRS") {
		t.Fatalf("warned without any forwarding header: %s", logs.String())
	}
	for range 5 {
		serve(h, "172.18.0.2:1", map[string]string{"X-Forwarded-For": "203.0.113.7"})
	}
	if got := strings.Count(logs.String(), "level=WARN"); got != 1 {
		t.Fatalf("warnings = %d, want exactly 1:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "level=WARN") {
		t.Fatalf("not a warning: %s", logs.String())
	}
}

func TestMiddlewareDoesNotWarnWhenTrustedProxiesAreConfigured(t *testing.T) {
	logs := captureLogs(t)
	h := Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}), Config{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}}, nil)
	serve(h, "10.0.0.2:1", map[string]string{"X-Forwarded-For": "203.0.113.7"})
	if strings.Contains(logs.String(), "BITACORA_TRUSTED_PROXY_CIDRS") {
		t.Fatalf("warned although proxies are configured: %s", logs.String())
	}
}

func TestClientBudgetKey(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tt := range []struct {
		name    string
		trusted []netip.Prefix
		remote  string
		headers map[string]string
		want    string
	}{
		{"unconfigured, direct private peer", nil, "192.168.1.5:1", nil, "192.168.1.5"},
		{"unconfigured, direct loopback peer", nil, "127.0.0.1:1", nil, "127.0.0.1"},
		{"unconfigured, direct unique-local ipv6 peer", nil, "[fd00::1]:1", nil, "fd00::1"},
		{"unconfigured, private peer with X-Forwarded-For", nil, "192.168.1.5:1", map[string]string{"X-Forwarded-For": "203.0.113.7"}, ""},
		{"unconfigured, private peer with Forwarded", nil, "192.168.1.5:1", map[string]string{"Forwarded": "for=203.0.113.7"}, ""},
		{"unconfigured, private peer with CF-Connecting-IP", nil, "192.168.1.5:1", map[string]string{"CF-Connecting-IP": "203.0.113.7"}, ""},
		{"unconfigured, private peer with X-Real-IP", nil, "192.168.1.5:1", map[string]string{"X-Real-IP": "203.0.113.7"}, ""},
		{"unconfigured, public peer ignores the header", nil, "198.51.100.9:1", map[string]string{"X-Forwarded-For": "203.0.113.7"}, "198.51.100.9"},
		{"unconfigured, unusable peer", nil, "@:0", nil, ""},
		{"configured, resolved client", trusted, "10.1.2.3:1", map[string]string{"X-Forwarded-For": "203.0.113.7"}, "203.0.113.7"},
		{"configured, trusted peer without a header", trusted, "10.1.2.3:1", nil, ""},
		{"configured, untrusted private peer", trusted, "192.168.1.5:1", nil, "192.168.1.5"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var got string
			h := Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = ClientBudgetKey(r) }), Config{TrustedProxies: tt.trusted}, nil)
			serve(h, tt.remote, tt.headers)
			if got != tt.want {
				t.Fatalf("ClientBudgetKey() = %q, want %q", got, tt.want)
			}
		})
	}
	if ClientBudgetKey(httptest.NewRequest(http.MethodGet, "/", nil)) != "" {
		t.Fatal("a request that never went through Middleware has no budget key")
	}
}

// Documents the current behaviour of ClientIP so a change is deliberate:
// behind ANY trusted proxy, CF-Connecting-IP wins over X-Forwarded-For. A proxy
// that is not Cloudflare and passes the header through lets a client choose its
// own address, charge somebody else's, or name a trusted address and escape
// per-client budgets (key ""). Such a proxy must overwrite or strip it.
func TestClientIPTrustsCFConnectingIPFromAnyTrustedPeer(t *testing.T) {
	trusted := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, tt := range []struct{ name, cf, wantIP, wantKey string }{
		{"client picks its own address", "198.51.100.1", "198.51.100.1", "198.51.100.1"},
		{"client charges a victim", "203.0.113.50", "203.0.113.50", "203.0.113.50"},
		{"client names a trusted address and escapes the budget", "10.9.9.9", "10.9.9.9", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var key string
			h := Middleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { key = ClientBudgetKey(r) }), Config{TrustedProxies: trusted}, nil)
			r := httptest.NewRequest(http.MethodGet, "http://hub/", nil)
			r.RemoteAddr = "10.0.0.2:1"
			r.Header.Set("X-Forwarded-For", "192.0.2.77") // what the proxy really saw
			r.Header.Set("CF-Connecting-IP", tt.cf)       // what the client sent through
			if got := ClientIP(r, trusted).String(); got != tt.wantIP {
				t.Fatalf("ClientIP() = %s, want %s", got, tt.wantIP)
			}
			h.ServeHTTP(httptest.NewRecorder(), r)
			if key != tt.wantKey {
				t.Fatalf("budget key = %q, want %q", key, tt.wantKey)
			}
		})
	}
}
