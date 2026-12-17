package pkgupdates

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// proxyStub is an HTTP forward proxy: it records every absolute-form request
// it is asked to make and forwards the ones whose host is in routes to a local
// server (so the tests need no DNS).
type proxyStub struct {
	*httptest.Server
	mu   sync.Mutex
	seen []string
}

func newProxyStub(t *testing.T, routes map[string]string) *proxyStub {
	t.Helper()
	p := &proxyStub{}
	p.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.seen = append(p.seen, r.URL.Host)
		p.mu.Unlock()
		target, ok := routes[r.URL.Host]
		if !ok {
			http.Error(w, "no route", http.StatusBadGateway)
			return
		}
		req, _ := http.NewRequest(r.Method, "http://"+target+r.URL.RequestURI(), nil)
		req.Header = r.Header.Clone()
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, v := range resp.Header {
			w.Header()[k] = v
		}
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	t.Cleanup(p.Close)
	return p
}

func (p *proxyStub) saw(host string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, h := range p.seen {
		if strings.HasPrefix(h, host) {
			return true
		}
	}
	return false
}

func proxyTo(p *proxyStub) func(*http.Request) (*url.URL, error) {
	u, _ := url.Parse(p.URL)
	return func(*http.Request) (*url.URL, error) { return u, nil }
}

// registryBehindProxy serves a registry that answers 401 with the given realm
// and a digest for the token "tok".
func registryBehindProxy(t *testing.T, realm string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer tok" {
			w.Header().Set("Docker-Content-Digest", "sha256:eeee")
			return
		}
		w.Header().Set("Www-Authenticate", `Bearer realm="`+realm+`",service="s"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(s.Close)
	return s
}

func TestRegistryClient_Digest_HonoursTheProxyEnvironment(t *testing.T) {
	registry := registryBehindProxy(t, "http://auth.example.test/token")
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"token":"tok"}`)) }))
	defer auth.Close()
	proxy := newProxyStub(t, map[string]string{"registry.example.test": serverHost(registry), "auth.example.test": serverHost(auth)})

	c := &registryClient{Scheme: "http", proxy: proxyTo(proxy)}
	ref := registryRef{Host: "registry.example.test", Repository: "a/b", Reference: "latest"}
	digest, ok := c.Digest(context.Background(), ref)
	if !ok || digest != "sha256:eeee" {
		t.Fatalf("a host that reaches registries only through a proxy must keep working: %q %v", digest, ok)
	}
	if !proxy.saw("registry.example.test") || !proxy.saw("auth.example.test") {
		t.Fatalf("requests did not go through the proxy: %v", proxy.seen)
	}
}

func TestRegistryClient_Digest_ProxyModeStillRefusesDangerousRealms(t *testing.T) {
	for _, realm := range []string{
		"http://169.254.169.254/latest/meta-data", // metadata
		"http://168.63.129.16/machine",            // Azure wireserver
		"http://10.0.0.5/token",                   // private literal, hostname origin
		"http://127.0.0.1:9/token",                // loopback literal
		"http://localhost/token",                  // loopback name
		"http://[64:ff9b::a00:5]/token",           // NAT64 -> 10.0.0.5
	} {
		registry := registryBehindProxy(t, realm)
		proxy := newProxyStub(t, map[string]string{"registry.example.test": serverHost(registry)})
		c := &registryClient{Scheme: "http", proxy: proxyTo(proxy)}
		ref := registryRef{Host: "registry.example.test", Repository: "a/b", Reference: "latest"}
		if _, ok := c.Digest(context.Background(), ref); ok {
			t.Errorf("realm %s: must be refused", realm)
		}
		u, _ := url.Parse(realm)
		if proxy.saw(u.Host) || proxy.saw(u.Hostname()) {
			t.Errorf("realm %s: the proxy was asked to connect to it", realm)
		}
	}
}

func TestRegistryClient_Digest_ProxyModeRefusesMetadataOrigin(t *testing.T) {
	proxy := newProxyStub(t, map[string]string{})
	c := &registryClient{Scheme: "http", proxy: proxyTo(proxy)}
	for _, host := range []string{"169.254.169.254", "168.63.129.16"} {
		if _, ok := c.Digest(context.Background(), registryRef{Host: host, Repository: "a/b", Reference: "latest"}); ok {
			t.Errorf("origin %s must be refused", host)
		}
		if proxy.saw(host) {
			t.Errorf("origin %s was forwarded to the proxy", host)
		}
	}
}

func TestRegistryClient_Digest_ProxyModeKeepsTokenOnTheOriginHost(t *testing.T) {
	var leaked bool
	var mu sync.Mutex
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			mu.Lock()
			leaked = true
			mu.Unlock()
		}
		w.Header().Set("Docker-Content-Digest", "sha256:ffff")
	}))
	defer other.Close()
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer tok" {
			http.Redirect(w, r, "http://cdn.example.test/blob", http.StatusFound)
			return
		}
		w.Header().Set("Www-Authenticate", `Bearer realm="http://auth.example.test/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer registry.Close()
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"token":"tok"}`)) }))
	defer auth.Close()
	proxy := newProxyStub(t, map[string]string{"registry.example.test": serverHost(registry), "auth.example.test": serverHost(auth), "cdn.example.test": serverHost(other)})
	c := &registryClient{Scheme: "http", proxy: proxyTo(proxy)}
	c.Digest(context.Background(), registryRef{Host: "registry.example.test", Repository: "a/b", Reference: "latest"})
	mu.Lock()
	defer mu.Unlock()
	if leaked {
		t.Fatal("the bearer token followed a redirect to another host through the proxy")
	}
}

func tokenHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"token":"tok"}`)) })
}
