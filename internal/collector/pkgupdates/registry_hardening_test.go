package pkgupdates

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRegistryClient_Digest_BoundsRedirectChain(t *testing.T) {
	var hits atomic.Int32
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		http.Redirect(w, r, fmt.Sprintf("%s/hop%d", srv.URL, n), http.StatusFound)
	}))
	defer srv.Close()

	c := &registryClient{HTTPClient: srv.Client(), Scheme: "http"}
	ref := registryRef{Host: serverHost(srv), Repository: "a/b", Reference: "latest"}
	if _, ok := c.Digest(context.Background(), ref); ok {
		t.Fatal("an endless redirect chain must not succeed")
	}
	if got := hits.Load(); got > int32(maxRedirects)+1 {
		t.Fatalf("followed %d requests, want at most %d", got, maxRedirects+1)
	}
}

func TestRegistryClient_Digest_DoesNotForwardBearerTokenOnRedirectToOtherHost(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			leaked.Store(true)
		}
		w.Header().Set("Docker-Content-Digest", "sha256:cccc")
	}))
	defer other.Close()

	var authServer *httptest.Server
	registry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer tok" {
			http.Redirect(w, r, other.URL+"/blob", http.StatusFound)
			return
		}
		w.Header().Set("Www-Authenticate", `Bearer realm="`+authServer.URL+`/token",service="s"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer registry.Close()
	authServer = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"token":"tok"}`))
	}))
	defer authServer.Close()

	c := &registryClient{HTTPClient: registry.Client(), Scheme: "http"}
	ref := registryRef{Host: serverHost(registry), Repository: "a/b", Reference: "latest"}
	c.Digest(context.Background(), ref)
	if leaked.Load() {
		t.Fatal("bearer token was forwarded to a different host")
	}
}

func TestRegistryClient_FetchToken_BoundsResponseSize(t *testing.T) {
	auth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"token":"%s"}`, strings.Repeat("a", 4<<20))
	}))
	defer auth.Close()
	c := &registryClient{HTTPClient: auth.Client(), Scheme: "http"}
	if tok, ok := c.fetchToken(context.Background(), newGuardedClient(serverHost(auth), true, 0, nil, nil), `Bearer realm="`+auth.URL+`/t"`); ok {
		t.Fatalf("an oversized token response must be rejected (got %d bytes)", len(tok))
	}
}

func TestClassifyIP(t *testing.T) {
	cases := map[string]ipClass{
		"8.8.8.8": classPublic, "2606:4700::1111": classPublic,
		"127.0.0.1": classLoopback, "::1": classLoopback,
		"169.254.10.1": classLinkLocal, "fe80::1": classLinkLocal,
		"10.1.2.3": classPrivate, "192.168.0.5": classPrivate, "172.16.0.1": classPrivate, "fd12::1": classPrivate,
		"100.64.0.9": classCGNAT, "::ffff:10.0.0.1": classPrivate,
		"169.254.169.254": classMetadata, "100.100.100.200": classMetadata, "fd00:ec2::254": classMetadata,
		"0.0.0.0": classOther, "239.1.1.1": classOther,
	}
	for in, want := range cases {
		if got := classifyIP(netip.MustParseAddr(in)); got != want {
			t.Errorf("classifyIP(%s) = %d, want %d", in, got, want)
		}
	}
}

func TestGuardedClient_ForeignLoopbackBlockedUnlessOriginIsLoopback(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer target.Close()

	// Trusted origin is some other (never dialed) host: a pointer to
	// loopback must be refused at dial time.
	c := newGuardedClient("registry.example.invalid", true, 0, nil, nil)
	if _, err := c.Get(target.URL); err == nil {
		t.Fatal("loopback destination must be refused when the origin is not loopback")
	}

	// Origin on loopback (private registry): same-class destination ok.
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer origin.Close()
	c = newGuardedClient(serverHost(origin), true, 0, nil, nil)
	resp, err := c.Get(origin.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	resp, err = c.Get(target.URL)
	if err != nil {
		t.Fatalf("same-class destination must be allowed after the origin was contacted: %v", err)
	}
	resp.Body.Close()
}

func TestGuardedClient_RejectsPlainHTTPUnlessConfigured(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	c := newGuardedClient(serverHost(srv), false, 0, nil, nil)
	if _, err := c.Get(srv.URL); err == nil {
		t.Fatal("http must be refused when the check was not configured as http")
	}
}

func TestRegistryClient_Digest_RejectsPlainHTTPRealmForHTTPSRegistry(t *testing.T) {
	var realmHit atomic.Bool
	realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		realmHit.Store(true)
		w.Write([]byte(`{"token":"tok"}`))
	}))
	defer realm.Close()
	registry := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer tok" {
			w.Header().Set("Docker-Content-Digest", "sha256:dddd")
			return
		}
		w.Header().Set("Www-Authenticate", `Bearer realm="`+realm.URL+`/token"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer registry.Close()

	pool := x509.NewCertPool()
	pool.AddCert(registry.Certificate())
	c := &registryClient{tlsConfig: &tls.Config{RootCAs: pool}}
	ref := registryRef{Host: serverHost(registry), Repository: "a/b", Reference: "latest"}
	if _, ok := c.Digest(context.Background(), ref); ok {
		t.Fatal("a plain-http realm for an https registry must be refused")
	}
	if realmHit.Load() {
		t.Fatal("the plain-http realm must not even be contacted")
	}
}
