package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/internal/websecurity"
)

func ingestFrom(h http.Handler, remote, token string) int {
	req := httptest.NewRequest(http.MethodPost, "/v1/ingest", strings.NewReader(""))
	req.RemoteAddr = remote
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code
}

// Behind a reverse proxy or tunnel every client shares the proxy's address.
// With no trusted proxies configured, bad tokens from anyone must not lock a
// valid agent out.
func TestSharedPrivatePeerCannotLockOutValidAgents(t *testing.T) {
	transport.UseCheapHashingForTests(t) // real Argon2id is covered by the other ingest tests
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if err := h.tokens.AddToken("host-a", "good-token"); err != nil {
		t.Fatal(err)
	}
	handler := newServerHandler(h.handler, websecurity.Config{}, func(*http.Request) bool { return false })
	for range transport.DefaultFailedAuthBurst + 5 {
		if code := ingestFrom(handler, "192.168.1.5:4000", "bad"); code != http.StatusUnauthorized {
			t.Fatalf("bad token status = %d, want 401", code)
		}
	}
	if code := ingestFrom(handler, "192.168.1.5:4000", "good-token"); code == http.StatusUnauthorized || code == http.StatusTooManyRequests {
		t.Fatalf("valid token behind a shared peer was refused: %d", code)
	}
}

func TestPublicPeerIsThrottledAndTrustedProxyClientsAreKeyedByRealAddress(t *testing.T) {
	transport.UseCheapHashingForTests(t) // real Argon2id is covered by the other ingest tests
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if err := h.tokens.AddToken("host-a", "good-token"); err != nil {
		t.Fatal(err)
	}
	// Direct public peer: throttled after the burst.
	direct := newServerHandler(h.handler, websecurity.Config{}, func(*http.Request) bool { return false })
	if !throttledWithin(func() int { return ingestFrom(direct, "203.0.113.5:4000", "bad") }) {
		t.Fatal("a public peer was never throttled")
	}
}

func TestTrustedProxyClientsDoNotShareABudget(t *testing.T) {
	transport.UseCheapHashingForTests(t) // real Argon2id is covered by the other ingest tests
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if err := h.tokens.AddToken("host-a", "good-token"); err != nil {
		t.Fatal(err)
	}
	cfg := websecurity.Config{TrustedProxies: []netip.Prefix{netip.MustParsePrefix("192.168.0.0/16")}}
	handler := newServerHandler(h.handler, cfg, func(*http.Request) bool { return false })
	send := func(client, token string) int {
		req := httptest.NewRequest(http.MethodPost, "/v1/ingest", strings.NewReader(""))
		req.RemoteAddr = "192.168.1.5:4000"
		req.Header.Set("X-Forwarded-For", client)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec.Code
	}
	if !throttledWithin(func() int { return send("203.0.113.9", "bad") }) {
		t.Fatal("an abusive client behind a trusted proxy was never throttled")
	}
	if code := send("198.51.100.2", "good-token"); code == http.StatusUnauthorized || code == http.StatusTooManyRequests {
		t.Fatalf("another client behind the same trusted proxy was refused: %d", code)
	}
}

// throttledWithin sends bad requests until one is refused with 429. The
// budget refills over time, and Argon2id is slow under -race, so the exact
// request that trips it varies; it must trip well within a few budgets.
func throttledWithin(send func() int) bool {
	for range 4 * transport.DefaultFailedAuthBurst {
		if send() == http.StatusTooManyRequests {
			return true
		}
	}
	return false
}
