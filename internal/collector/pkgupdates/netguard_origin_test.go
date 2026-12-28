package pkgupdates

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The origin comes from container image names, so even it must never be a
// cloud-metadata or link-local address. Loopback and private origins stay
// legitimate (local registries).
func TestGuardedClient_OriginCannotBeMetadataOrLinkLocal(t *testing.T) {
	for _, origin := range []string{"169.254.169.254", "169.254.1.1", "168.63.129.16", "100.100.100.200", "[fd00:ec2::254]", "[fe80::1]"} {
		c := newGuardedClient(origin, true, 2*time.Second, nil, nil)
		start := time.Now()
		_, err := c.Get("http://" + origin + "/")
		if err == nil || !errors.Is(err, errBlockedDestination) {
			t.Errorf("origin %s: want errBlockedDestination, got %v", origin, err)
		}
		if time.Since(start) > time.Second {
			t.Errorf("origin %s: blocked only after a timeout; it must be refused before connecting", origin)
		}
	}
}

func TestGuardedClient_LoopbackOriginStillWorks(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c := newGuardedClient(serverHost(srv), true, 0, nil, nil)
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("a loopback registry is legitimate: %v", err)
	}
	resp.Body.Close()
}

func TestDestGuard_OriginIsSingleClass(t *testing.T) {
	g := &destGuard{}
	if err := g.recordOrigin(classPrivate); err != nil {
		t.Fatal(err)
	}
	if err := g.recordOrigin(classPrivate); err != nil {
		t.Fatalf("another dial of the same class must be fine: %v", err)
	}
	if err := g.recordOrigin(classLoopback); err == nil {
		t.Fatal("an origin that also resolves to loopback must be refused (rebinding to a second class)")
	}
	if !g.permitted(classPrivate) || g.permitted(classLoopback) || g.permitted(classLinkLocal) || g.permitted(classMetadata) || !g.permitted(classPublic) {
		t.Fatal("a private origin may reach private and public destinations only")
	}
	lo := &destGuard{}
	_ = lo.recordOrigin(classLoopback)
	if !lo.permitted(classLoopback) || lo.permitted(classPrivate) {
		t.Fatal("a loopback origin may reach loopback only (plus public)")
	}
}
