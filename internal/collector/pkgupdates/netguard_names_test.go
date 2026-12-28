package pkgupdates

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"testing"
)

func stubDNS(t *testing.T, table map[string][]string) {
	t.Helper()
	old := lookupNetIP
	lookupNetIP = func(_ context.Context, host string) ([]netip.Addr, error) {
		addrs, ok := table[host]
		if !ok {
			return nil, errors.New("no such host") // proxy-only hosts have no external DNS
		}
		var out []netip.Addr
		for _, a := range addrs {
			out = append(out, netip.MustParseAddr(a))
		}
		return out, nil
	}
	t.Cleanup(func() { lookupNetIP = old })
}

const publicOrigin = "reg.registry-test.com"

func digestViaProxyWithRealm(t *testing.T, origin, realm string) (proxy *proxyStub, ok bool) {
	t.Helper()
	registry := registryBehindProxy(t, realm)
	proxy = newProxyStub(t, map[string]string{origin: serverHost(registry)})
	c := &registryClient{Scheme: "http", proxy: proxyTo(proxy)}
	_, ok = c.Digest(context.Background(), registryRef{Host: origin, Repository: "a/b", Reference: "latest"})
	return proxy, ok
}

func TestProxyMode_RefusesUnsafeUntrustedHostnames(t *testing.T) {
	stubDNS(t, map[string][]string{
		"resolves-internal.public-test.com": {"10.0.0.9"},
		"resolves-mixed.public-test.com":    {"93.184.216.34", "192.168.1.1"},
		"resolves-loopback.public-test.com": {"127.0.0.1"},
		"resolves-metadata.public-test.com": {"169.254.169.254"},
	})
	for _, host := range []string{
		// non-canonical numeric forms (inet_aton style)
		"2130706433", "0x7f000001", "0177.0.0.1", "127.1", "0x7f.1", "0x7f.0.0.1", "10.1", "0xa9fea9fe",
		// metadata names and single labels
		"metadata.google.internal", "metadata", "instance-data", "metadata.azure.internal", "intranet",
		// special-use suffixes
		"admin.corp", "router.lan", "nas.home.arpa", "x.local", "a.localhost", "x.home", "a.test", "b.invalid", "c.example", "d.onion", "e.alt", "svc.internal",
		// resolves locally to something not permitted
		"resolves-internal.public-test.com", "resolves-mixed.public-test.com", "resolves-loopback.public-test.com", "resolves-metadata.public-test.com",
		// malformed (underscores are valid: compose/swarm service names)
		"a..b.public-test.com", "auth.public-test.com..",
	} {
		realm := "http://" + host + "/token"
		proxy, ok := digestViaProxyWithRealm(t, publicOrigin, realm)
		if ok {
			t.Errorf("realm host %q must be refused in proxy mode", host)
		}
		if proxy.saw(host) {
			t.Errorf("realm host %q: the proxy was asked to connect to it", host)
		}
	}
}

func TestProxyMode_RefusesPercentEscapedHost(t *testing.T) {
	proxy, ok := digestViaProxyWithRealm(t, publicOrigin, "http://auth%2eevil.com/token")
	if ok || proxy.saw("auth") {
		t.Fatalf("a percent-escaped host must be refused (ok=%v, seen=%v)", ok, proxy.seen)
	}
}

func TestProxyMode_PublicRealmsOnAnotherHostStillWork(t *testing.T) {
	stubDNS(t, map[string][]string{
		"auth.docker.io": {"98.85.153.80"},
		"ghcr.io":        {"140.82.112.33"},
		"quay.io":        {"52.1.1.1"},
		// auth.proxy-only.com has no local DNS: falls back to the name rules.
	})
	for _, host := range []string{"auth.docker.io", "ghcr.io", "quay.io", "auth.proxy-only.com", "auth.docker.io."} {
		auth := httptest.NewServer(tokenHandler())
		registry := registryBehindProxy(t, "http://"+host+"/token")
		proxy := newProxyStub(t, map[string]string{
			publicOrigin:     serverHost(registry),
			host:             serverHost(auth),
			"auth.docker.io": serverHost(auth), "ghcr.io": serverHost(auth), "quay.io": serverHost(auth), "auth.proxy-only.com": serverHost(auth),
		})
		c := &registryClient{Scheme: "http", proxy: proxyTo(proxy)}
		if d, ok := c.Digest(context.Background(), registryRef{Host: publicOrigin, Repository: "a/b", Reference: "latest"}); !ok || d != "sha256:eeee" {
			t.Errorf("realm host %q must keep working through a proxy: %q %v (seen %v)", host, d, ok, proxy.seen)
		}
		auth.Close()
	}
}

func TestProxyMode_PrivateRegistryKeepsItsOwnAuthService(t *testing.T) {
	stubDNS(t, map[string][]string{"auth.corp": {"10.0.0.7"}, "registry.corp": {"10.0.0.6"}})
	// Origin under .corp: a realm under the same suffix is legitimate.
	registry := registryBehindProxy(t, "http://auth.corp/token")
	auth := httptest.NewServer(tokenHandler())
	defer auth.Close()
	proxy := newProxyStub(t, map[string]string{"registry.corp": serverHost(registry), "auth.corp": serverHost(auth)})
	c := &registryClient{Scheme: "http", proxy: proxyTo(proxy)}
	if d, ok := c.Digest(context.Background(), registryRef{Host: "registry.corp", Repository: "a/b", Reference: "latest"}); !ok || d != "sha256:eeee" {
		t.Fatalf("a private registry with its own auth service must keep working: %q %v", d, ok)
	}
	// ...but the same private registry may not point at another special suffix.
	registry2 := registryBehindProxy(t, "http://router.lan/token")
	proxy2 := newProxyStub(t, map[string]string{"registry.corp": serverHost(registry2)})
	c2 := &registryClient{Scheme: "http", proxy: proxyTo(proxy2)}
	if _, ok := c2.Digest(context.Background(), registryRef{Host: "registry.corp", Repository: "a/b", Reference: "latest"}); ok || proxy2.saw("router.lan") {
		t.Fatal("a .corp registry must not reach a .lan realm")
	}
}

func TestGuard_NonCanonicalNumericHostsAreRefusedInDirectModeToo(t *testing.T) {
	for _, h := range []string{"2130706433", "0x7f000001", "0177.0.0.1", "127.1", "0x7f.1"} {
		c := newGuardedClient("origin.example.com", true, 0, nil, nil)
		u := &url.URL{Scheme: "http", Host: h, Path: "/"}
		if _, err := c.Get(u.String()); err == nil || !errors.Is(err, errBlockedDestination) {
			t.Errorf("%s: want errBlockedDestination, got %v", h, err)
		}
	}
}

func TestProxyMode_SameSuffixStillChecksTheResolvedClass(t *testing.T) {
	stubDNS(t, map[string][]string{
		"loop.corp":   {"127.0.0.1"},
		"meta.corp":   {"169.254.169.254"},
		"link.corp":   {"169.254.7.7"},
		"mixed.corp":  {"10.0.0.9", "127.0.0.1"},
		"fine.corp":   {"10.0.0.9"},
		"public.corp": {"93.184.216.34"},
	})
	for host, want := range map[string]bool{"loop.corp": false, "meta.corp": false, "link.corp": false, "mixed.corp": false, "fine.corp": true, "public.corp": true} {
		registry := registryBehindProxy(t, "http://"+host+"/token")
		auth := httptest.NewServer(tokenHandler())
		proxy := newProxyStub(t, map[string]string{"registry.corp": serverHost(registry), host: serverHost(auth)})
		c := &registryClient{Scheme: "http", proxy: proxyTo(proxy)}
		_, ok := c.Digest(context.Background(), registryRef{Host: "registry.corp", Repository: "a/b", Reference: "latest"})
		auth.Close()
		if ok != want {
			t.Errorf("realm %s under the origin's own suffix: ok=%v, want %v", host, ok, want)
		}
		if !want && proxy.saw(host) {
			t.Errorf("realm %s: the proxy was asked to connect to it", host)
		}
	}
}

func TestProxyMode_MetadataNamedOriginIsRefused(t *testing.T) {
	for _, host := range []string{"metadata.google.internal", "instance-data", "metadata"} {
		proxy := newProxyStub(t, map[string]string{})
		c := &registryClient{Scheme: "http", proxy: proxyTo(proxy)}
		if _, ok := c.Digest(context.Background(), registryRef{Host: host, Repository: "x", Reference: "latest"}); ok || proxy.saw(host) {
			t.Errorf("origin %s must not be requested through the proxy", host)
		}
	}
}

func TestNormalizeHost_AcceptsUnderscores(t *testing.T) {
	for _, h := range []string{"my_registry", "my_registry.local", "a_b-c.example.com"} {
		if _, err := normalizeHost(h); err != nil {
			t.Errorf("%s must be accepted (compose/swarm service names): %v", h, err)
		}
	}
	c := newGuardedClient("my_registry:5000", true, 0, nil, nil)
	if _, err := c.Get("http://my_registry:5000/"); errors.Is(err, errBlockedDestination) {
		t.Fatalf("a compose-style origin must not be refused by the guard: %v", err)
	}
}

func TestZonedAddressesAreClassifiedWithoutTheZone(t *testing.T) {
	for in, want := range map[string]ipClass{
		"fd00:ec2::254%eth0": classMetadata,
		"fe80::1%eth0":       classLinkLocal,
		"::1%lo":             classLoopback,
		"2606:4700::1111%x":  classPublic,
	} {
		if got := classifyIP(netip.MustParseAddr(in)); got != want {
			t.Errorf("classifyIP(%s) = %d, want %d", in, got, want)
		}
	}
	g := &destGuard{}
	if err := g.checkHost("fd00:ec2::254%eth0", false, false); err == nil {
		t.Fatal("a zoned literal must be refused for an untrusted hop")
	}
	if err := g.checkHost("2606:4700::1111%eth0", false, false); err == nil {
		t.Fatal("any zoned literal is refused for an untrusted hop")
	}
}
