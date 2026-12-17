package pkgupdates

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// Outbound policy for the update checks (registry digests, token realms,
// Unraid plugin manifests).
//
// The first host a request goes to (the registry named by the image, or the
// URL in the plugin file) is the one the operator already trusts: it is
// dialed without restriction, so private registries on a LAN keep working.
// Everything that host can then point us at — a token realm, a redirect —
// is untrusted input and may only reach:
//   - public addresses, or
//   - addresses in the same restricted class(es) the trusted host itself
//     lives in (a registry on 10.0.0.0/8 may use an auth service on
//     10.0.0.0/8; a public registry can never aim us at 10.x, loopback,
//     link-local or CGNAT).
//
// Cloud metadata endpoints are never reachable from untrusted pointers. The
// check runs in net.Dialer.Control, i.e. on the address actually being
// connected, so DNS rebinding cannot swap in a different IP after a
// pre-check.

const (
	maxRedirects      = 3
	maxTokenBodyBytes = 64 << 10
	maxHeaderBytes    = 64 << 10
	defaultCheckTime  = 10 * time.Second
)

type ipClass uint8

const (
	classPublic ipClass = iota
	classLoopback
	classLinkLocal
	classPrivate
	classCGNAT
	classOther // unspecified, multicast, reserved
	classMetadata
)

var (
	cgnatPrefix   = netip.MustParsePrefix("100.64.0.0/10")
	metadataAddrs = []netip.Addr{
		netip.MustParseAddr("169.254.169.254"), // AWS, GCP, Azure IMDS, OpenStack
		netip.MustParseAddr("fd00:ec2::254"),   // AWS IPv6
		netip.MustParseAddr("100.100.100.200"), // Alibaba
		netip.MustParseAddr("168.63.129.16"),   // Azure wireserver
	}

	// Special-purpose ranges (IANA special-purpose address registries) that
	// are not ordinary global unicast. Anything here is never "public".
	specialV4 = mustPrefixes("0.0.0.0/8", "192.0.0.0/24", "192.0.2.0/24", "192.31.196.0/24",
		"192.52.193.0/24", "192.88.99.0/24", "192.175.48.0/24", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4")
	specialV6 = mustPrefixes("100::/64", "2001:2::/48", "2001:10::/28", "2001:20::/28", "2001:db8::/32",
		"3fff::/20", "5f00::/16", "fec0::/10",
		// NAT64 local-use (RFC 8215): the embedding layout is operator-defined,
		// so the whole range is non-public and never decoded.
		"64:ff9b:1::/48")
	globalV6  = netip.MustParsePrefix("2000::/3")
	nat64     = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour = netip.MustParsePrefix("2002::/16")
	teredo    = netip.MustParsePrefix("2001::/32")
)

func mustPrefixes(ps ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ps))
	for i, p := range ps {
		out[i] = netip.MustParsePrefix(p)
	}
	return out
}

func inAny(ip netip.Addr, ps []netip.Prefix) bool {
	for _, p := range ps {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// embeddedV4 returns the IPv4 destination(s) an IPv6 address tunnels or
// translates to, so the real target is classified rather than the wrapper.
func embeddedV4(ip netip.Addr) []netip.Addr {
	b := ip.As16()
	v4 := func(a, b2, c, d byte) netip.Addr { return netip.AddrFrom4([4]byte{a, b2, c, d}) }
	switch {
	case nat64.Contains(ip):
		return []netip.Addr{v4(b[12], b[13], b[14], b[15])}
	case sixToFour.Contains(ip):
		return []netip.Addr{v4(b[2], b[3], b[4], b[5])}
	case teredo.Contains(ip):
		// Server in bytes 4..7; client address is stored inverted.
		return []netip.Addr{v4(b[4], b[5], b[6], b[7]), v4(^b[12], ^b[13], ^b[14], ^b[15])}
	}
	// IPv4-compatible ::a.b.c.d (deprecated), excluding :: and ::1.
	var zero [12]byte
	if [12]byte(b[:12]) == zero && ip != netip.IPv6Unspecified() && ip != netip.IPv6Loopback() {
		return []netip.Addr{v4(b[12], b[13], b[14], b[15])}
	}
	return nil
}

// classifyIP is deny-by-default: only ordinary global unicast is public.
// For addresses that embed an IPv4 destination the embedded address decides
// (most restrictive wins), so tunnel and translation forms cannot launder a
// private or metadata target into "public".
func classifyIP(ip netip.Addr) ipClass {
	// The zone is not part of the address: fd00:ec2::254%eth0 is the AWS
	// metadata address.
	ip = ip.Unmap().WithZone("")
	for _, m := range metadataAddrs {
		if ip == m {
			return classMetadata
		}
	}
	if ip.Is6() {
		if emb := embeddedV4(ip); emb != nil {
			worst := classPublic
			for _, e := range emb {
				if c := classifyIP(e); c == classMetadata {
					return classMetadata
				} else if c != classPublic && worst == classPublic {
					worst = c
				}
			}
			if worst != classPublic {
				return worst
			}
			if ip.Is4In6() || !nat64.Contains(ip) && !sixToFour.Contains(ip) && !teredo.Contains(ip) {
				return classOther // IPv4-compatible form: never a real public destination
			}
			return classPublic
		}
	}
	switch {
	case ip.IsLoopback():
		return classLoopback
	case ip.IsLinkLocalUnicast(), ip.IsLinkLocalMulticast(), ip.IsInterfaceLocalMulticast():
		return classLinkLocal
	case ip.IsPrivate():
		return classPrivate
	case ip.Is4() && cgnatPrefix.Contains(ip):
		return classCGNAT
	case !ip.IsGlobalUnicast():
		return classOther
	}
	if ip.Is4() {
		if inAny(ip, specialV4) {
			return classOther
		}
		return classPublic
	}
	if !globalV6.Contains(ip) || inAny(ip, specialV6) {
		return classOther
	}
	return classPublic
}

// destGuard tracks the class of the trusted origin and filters everything
// else. One guard serves one logical check (one Digest call, one fetch).
//
// Rules:
//   - Metadata and link-local addresses are never reachable, not even as the
//     origin: the origin comes from container image names.
//   - The origin must be a single address class (a name that resolves to
//     both a private and a loopback address is refused), so a private origin
//     cannot be used to reach loopback or the reverse.
//   - Any other destination (token realm, redirect) must be public or in
//     exactly the origin's class.
type destGuard struct {
	mu          sync.Mutex
	originClass ipClass
	originSet   bool
	// originName is the normalized hostname of the origin ("" for a literal IP).
	originName string
	// allowHTTP is true only when the check itself was configured as plain
	// http; otherwise redirects and realms must be https.
	allowHTTP bool
}

func neverReachable(c ipClass) bool { return c == classMetadata || c == classLinkLocal }

func (g *destGuard) recordOrigin(c ipClass) error {
	if neverReachable(c) {
		return errBlockedDestination
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.originSet {
		g.originClass, g.originSet = c, true
		return nil
	}
	if g.originClass != c {
		return errBlockedDestination
	}
	return nil
}

func (g *destGuard) permitted(c ipClass) bool {
	if c == classPublic {
		return true
	}
	if neverReachable(c) {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.originSet && g.originClass == c
}

// Names that are never legitimate untrusted destinations when a proxy (which
// resolves from its own network position) would connect to them.
var (
	metadataNames = map[string]bool{
		"metadata": true, "metadata.google.internal": true, "metadata.goog": true,
		"instance-data": true, "instance-data.ec2.internal": true,
		"metadata.azure.internal": true, "metadata.tencentyun.com": true,
		"metadata.platformequinix.com": true, "metadata.packet.net": true,
	}
	specialSuffixes = []string{"internal", "local", "localhost", "lan", "home.arpa", "corp", "home", "test", "invalid", "example", "onion", "alt"}
	// proxyLookupTimeout bounds the best-effort local resolution.
	proxyLookupTimeout = 2 * time.Second
)

// normalizeHost lowercases, strips a single trailing dot and requires
// letters-digits-hyphen-underscore labels (IDN must already be punycode;
// underscores are accepted for compose/swarm service names like my_registry), no empty
// labels and no escapes.
func normalizeHost(h string) (string, error) {
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if h == "" || len(h) > 253 {
		return "", errBlockedDestination
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return "", errBlockedDestination
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
				return "", errBlockedDestination
			}
		}
	}
	return h, nil
}

// numericTLD reports whether the last label is all digits or 0x-hex: not a
// valid DNS TLD, but many resolvers and proxies read such hosts (2130706433,
// 0x7f000001, 0177.0.0.1, 127.1, 0x7f.1) as an IPv4 address (inet_aton).
func numericTLD(h string) bool {
	last := h[strings.LastIndexByte(h, '.')+1:]
	if last == "" {
		return false
	}
	if strings.HasPrefix(last, "0x") {
		rest := last[2:]
		if rest == "" {
			return true
		}
		for i := 0; i < len(rest); i++ {
			c := rest[i]
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(last); i++ {
		if last[i] < '0' || last[i] > '9' {
			return false
		}
	}
	return true
}

func hasSuffixLabel(h, suffix string) bool { return h == suffix || strings.HasSuffix(h, "."+suffix) }

// checkHost is the URL-level destination check. Literal IPs are classified;
// every other host must be a well-formed DNS name that is not a numeric
// (inet_aton style) form. In proxy mode the proxy resolves names from its own
// network position, so untrusted hops (anything but the origin) also get the
// name rules and a best-effort local resolution (see checkProxiedName).
func (g *destGuard) checkHost(hostname string, isOrigin, proxied bool) error {
	if ip, err := netip.ParseAddr(strings.Trim(hostname, "[]")); err == nil {
		c := classifyIP(ip)
		if ip.Zone() != "" && !isOrigin {
			return errBlockedDestination // scoped addresses are only ever local
		}
		if isOrigin {
			return g.recordOrigin(c)
		}
		if !g.permitted(c) {
			return errBlockedDestination
		}
		return nil
	}
	name, err := normalizeHost(hostname)
	if err != nil || numericTLD(name) {
		return errBlockedDestination
	}
	if hasSuffixLabel(name, "localhost") {
		if isOrigin {
			return g.recordOrigin(classLoopback)
		}
		if !g.permitted(classLoopback) {
			return errBlockedDestination
		}
		return nil
	}
	if proxied {
		if metadataNames[name] {
			return errBlockedDestination // also as the origin: an image named metadata.google.internal/x
		}
		if !isOrigin {
			return g.checkProxiedName(name)
		}
	}
	return nil
}

// checkProxiedName applies, to an untrusted name a proxy would resolve:
//   - metadata names and single-label names are refused, and names under
//     special-use suffixes that are never public are refused unless the
//     origin is itself under the same suffix (a private registry with a
//     private auth service) or a restricted-class literal address;
//   - best effort: resolve locally with a short timeout. If it resolves and
//     any address is not permitted for this origin, refuse. If resolution
//     fails (proxy-only hosts often have no external DNS) the name rules are
//     all that apply.
//
// Residual risk: a public-looking name that only the proxy resolves to an
// internal address cannot be detected here; that is the proxy's policy.
func (g *destGuard) checkProxiedName(name string) error {
	sameSuffix := false
	if !strings.Contains(name, ".") {
		if g.originName == "" || strings.Contains(g.originName, ".") {
			return errBlockedDestination
		}
		sameSuffix = true
	}
	for _, suffix := range specialSuffixes {
		if hasSuffixLabel(name, suffix) {
			if !hasSuffixLabel(g.originName, suffix) && !g.originRestricted() {
				return errBlockedDestination
			}
			sameSuffix = true
			break
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), proxyLookupTimeout)
	defer cancel()
	addrs, err := lookupNetIP(ctx, name)
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		c := classifyIP(a)
		if neverReachable(c) {
			return errBlockedDestination
		}
		if sameSuffix {
			// Under the origin's own special-use suffix: public, or the
			// origin's own class (a literal origin's class; for a name
			// origin, the private ranges such suffixes live in). Never
			// loopback unless the origin is loopback.
			if c != classPublic && !g.sameSuffixClassOK(c) {
				return errBlockedDestination
			}
			continue
		}
		if !g.permitted(c) {
			return errBlockedDestination
		}
	}
	return nil
}

func (g *destGuard) sameSuffixClassOK(c ipClass) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.originSet {
		return c == g.originClass
	}
	return c == classPrivate
}

func (g *destGuard) originRestricted() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.originSet && g.originClass != classPublic
}

func controlFor(onAddr func(ipClass) error) func(network, address string, _ syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil {
			return err
		}
		return onAddr(classifyIP(ip))
	}
}

var errBlockedDestination = errors.New("pkgupdates: destination address not allowed")

// newGuardedClient builds the http.Client for one check against origin
// (host[:port] of the trusted first hop). tlsCfg is nil in production.
//
// proxy is http.ProxyFromEnvironment in production, so hosts that reach
// registries only through HTTP(S)_PROXY keep working. Through a proxy the
// dial-time check would see the proxy rather than the destination, so the
// operator-configured proxy is dialed unrestricted and the destination
// policy is applied at URL level before each request and redirect (literal
// IPs, localhost names, schemes, redirect count, token only to the origin
// host:port). The proxy then resolves names: DNS-rebinding protection for
// proxied checks is the proxy's job. nil proxy means direct connections.
func newGuardedClient(origin string, allowHTTP bool, timeout time.Duration, tlsCfg *tls.Config, proxy func(*http.Request) (*url.URL, error)) *http.Client {
	if timeout <= 0 {
		timeout = defaultCheckTime
	}
	g := &destGuard{allowHTTP: allowHTTP}
	g.originName = originHostname(origin)

	mk := func(control func(string, string, syscall.RawConn) error, proxy func(*http.Request) (*url.URL, error)) *http.Transport {
		d := &net.Dialer{Timeout: 5 * time.Second, Control: control}
		return &http.Transport{
			DialContext:            d.DialContext,
			TLSClientConfig:        tlsCfg,
			TLSHandshakeTimeout:    5 * time.Second,
			ResponseHeaderTimeout:  timeout,
			MaxResponseHeaderBytes: maxHeaderBytes,
			DisableKeepAlives:      true,
			Proxy:                  proxy,
		}
	}
	originTransport := mk(controlFor(g.recordOriginOnDial), nil)
	foreignTransport := mk(controlFor(func(c ipClass) error {
		if !g.permitted(c) {
			return errBlockedDestination
		}
		return nil
	}), nil)
	proxiedTransport := mk(nil, proxy)

	return &http.Client{
		Timeout: timeout,
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.Scheme != "https" && !(g.allowHTTP && r.URL.Scheme == "http") {
				return nil, fmt.Errorf("pkgupdates: scheme %q not allowed", r.URL.Scheme)
			}
			isOrigin := r.URL.Host == origin
			proxied := false
			if proxy != nil {
				if u, err := proxy(r); err == nil && u != nil {
					proxied = true
				}
			}
			if err := g.checkHost(r.URL.Hostname(), isOrigin, proxied); err != nil {
				return nil, err
			}
			if proxied {
				return proxiedTransport.RoundTrip(r)
			}
			if isOrigin {
				return originTransport.RoundTrip(r)
			}
			return foreignTransport.RoundTrip(r)
		}),
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) > maxRedirects {
				return fmt.Errorf("pkgupdates: stopped after %d redirects", maxRedirects)
			}
			// Credentials never follow a request to another host:port.
			if req.URL.Host != via[0].URL.Host {
				req.Header.Del("Authorization")
			}
			return nil
		},
	}
}

func (g *destGuard) recordOriginOnDial(c ipClass) error { return g.recordOrigin(c) }

// logCheckFailure leaves a trace when a check fails: a blocked destination is
// a security-relevant event (rate-limited warning); anything else is debug.
func logCheckFailure(what, host string, err error) {
	if err == nil {
		return
	}
	if errors.Is(err, errBlockedDestination) || strings.Contains(err.Error(), "not allowed") {
		now := time.Now().UnixNano()
		last := lastBlockedWarn.Load()
		if now-last >= int64(time.Minute) && lastBlockedWarn.CompareAndSwap(last, now) {
			slog.Warn("pkgupdates: update check refused an unsafe destination", "step", what, "host", host, "err", err)
			return
		}
	}
	slog.Debug("pkgupdates: update check failed", "step", what, "host", host, "err", err)
}

var lastBlockedWarn atomic.Int64

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// lookupNetIP resolves a hostname locally for the proxy-mode name check.
// A variable so tests can stub DNS.
var lookupNetIP = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// originHostname returns the normalized DNS name of origin (host[:port]), or
// "" when the origin is a literal IP or malformed.
func originHostname(origin string) string {
	host := origin
	if h, _, err := net.SplitHostPort(origin); err == nil {
		host = h
	}
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return ""
	}
	n, err := normalizeHost(host)
	if err != nil {
		return ""
	}
	return n
}
