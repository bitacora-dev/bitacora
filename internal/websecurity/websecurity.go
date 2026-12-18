// Package websecurity provides HTTP boundary protections for the hub.
package websecurity

import (
	"container/list"
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"github.com/bitacora-dev/bitacora/internal/agentkit"
)

const (
	defaultLoginRate  = 5
	defaultLoginBurst = 5
	defaultPairRate   = 10
	defaultPairBurst  = 10
	// The ADR-0032 agent kit routes are unauthenticated downloads of tens
	// of megabytes. One install fetches three files, so the burst lets ten
	// installs start at once from one address — a fleet behind one NAT —
	// and the refill keeps a single address from turning the hub into a
	// bandwidth sink.
	defaultAgentKitRate  = 30
	defaultAgentKitBurst = 30
)

// Config is deliberately explicit: forwarding headers are untrusted unless
// the immediate peer belongs to TrustedProxies.
type Config struct {
	TrustedProxies []netip.Prefix
	LoginRate      rate.Limit
	LoginBurst     int
	PairRate       rate.Limit
	PairBurst      int
	// AgentKitRate and AgentKitBurst budget GET/HEAD on the agent kit
	// routes per client address (ADR-0032). Zero means the default.
	AgentKitRate  rate.Limit
	AgentKitBurst int

	// now is the clock the budgets are charged and refilled at. Nil means
	// time.Now; tests in this package freeze it so a slow run cannot pass
	// for a refill.
	now func() time.Time
}

// ConfigFromEnv reads the hub's reverse-proxy and request-rate settings.
// BITACORA_TRUSTED_PROXY_CIDRS defaults to no trusted proxies, so client
// supplied forwarding headers are never accepted by default. Rate variables
// are requests per minute: BITACORA_LOGIN_RATE_PER_MINUTE,
// BITACORA_LOGIN_RATE_BURST, BITACORA_PAIR_RATE_PER_MINUTE,
// BITACORA_PAIR_RATE_BURST, BITACORA_AGENT_KIT_RATE_PER_MINUTE and
// BITACORA_AGENT_KIT_RATE_BURST.
func ConfigFromEnv() (Config, error) {
	cfg := Config{
		LoginRate:     rate.Limit(float64(defaultLoginRate) / 60),
		LoginBurst:    defaultLoginBurst,
		PairRate:      rate.Limit(float64(defaultPairRate) / 60),
		PairBurst:     defaultPairBurst,
		AgentKitRate:  rate.Limit(float64(defaultAgentKitRate) / 60),
		AgentKitBurst: defaultAgentKitBurst,
	}
	for _, raw := range strings.Split(os.Getenv("BITACORA_TRUSTED_PROXY_CIDRS"), ",") {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(raw)
		if err != nil {
			return Config{}, fmt.Errorf("parsing BITACORA_TRUSTED_PROXY_CIDRS: %w", err)
		}
		cfg.TrustedProxies = append(cfg.TrustedProxies, prefix)
	}
	var err error
	if cfg.LoginRate, err = rateFromEnv("BITACORA_LOGIN_RATE_PER_MINUTE", cfg.LoginRate); err != nil {
		return Config{}, err
	}
	if cfg.LoginBurst, err = positiveIntFromEnv("BITACORA_LOGIN_RATE_BURST", cfg.LoginBurst); err != nil {
		return Config{}, err
	}
	if cfg.PairRate, err = rateFromEnv("BITACORA_PAIR_RATE_PER_MINUTE", cfg.PairRate); err != nil {
		return Config{}, err
	}
	if cfg.PairBurst, err = positiveIntFromEnv("BITACORA_PAIR_RATE_BURST", cfg.PairBurst); err != nil {
		return Config{}, err
	}
	if cfg.AgentKitRate, err = rateFromEnv("BITACORA_AGENT_KIT_RATE_PER_MINUTE", cfg.AgentKitRate); err != nil {
		return Config{}, err
	}
	if cfg.AgentKitBurst, err = positiveIntFromEnv("BITACORA_AGENT_KIT_RATE_BURST", cfg.AgentKitBurst); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func rateFromEnv(name string, fallback rate.Limit) (rate.Limit, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.ParseFloat(raw, 64)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive number of requests per minute", name)
	}
	return rate.Limit(value / 60), nil
}

func positiveIntFromEnv(name string, fallback int) (int, error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return fallback, nil
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value <= 0 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return value, nil
}

// ClientIP uses the socket peer unless that peer is explicitly trusted. A
// trusted Cloudflare/reverse-proxy peer may supply CF-Connecting-IP or XFF.
//
// SECURITY: CF-Connecting-IP is honoured whenever the peer is trusted and takes
// precedence over X-Forwarded-For. That is right behind Cloudflare, which sets
// it itself, but any other trusted proxy MUST strip or overwrite
// CF-Connecting-IP on the way in; otherwise a client can forge its own address
// by sending it. See docs/setup/blindaje-origen-cloudflare.md.
func ClientIP(r *http.Request, trusted []netip.Prefix) netip.Addr {
	peer, err := peerAddr(r.RemoteAddr)
	if err != nil || !isTrusted(peer, trusted) {
		return peer
	}
	if cf, err := netip.ParseAddr(strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))); err == nil {
		return cf.Unmap()
	}
	// Proxies append the address they saw to X-Forwarded-For, so the left-most
	// entries are whatever the client claimed. Walk from the right, past our
	// own trusted hops, and stop at the first address that is not one: that is
	// the nearest hop a trusted proxy actually observed. An unparsable entry
	// cannot have been written by a proxy, so it ends the walk at the peer.
	//
	// A proxy may append its observation as a separate header line rather
	// than extending the existing one, so every line counts, in order.
	entries := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(entries) - 1; i >= 0; i-- {
		ip, err := forwardedAddr(entries[i])
		if err != nil {
			return peer
		}
		if !isTrusted(ip, trusted) {
			return ip
		}
	}
	return peer
}

// forwardedAddr parses one X-Forwarded-For entry: a bare address, or one with
// a port ("203.0.113.9:5555", "[2001:db8::1]:443") that some proxies append.
func forwardedAddr(raw string) (netip.Addr, error) {
	raw = strings.TrimSpace(raw)
	if ip, err := netip.ParseAddr(raw); err == nil {
		return ip.Unmap(), nil
	}
	ap, err := netip.ParseAddrPort(raw)
	if err != nil {
		return netip.Addr{}, err
	}
	return ap.Addr().Unmap(), nil
}

func peerAddr(raw string) (netip.Addr, error) {
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		host = raw
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, err
	}
	return ip.Unmap(), nil
}

func isTrusted(ip netip.Addr, prefixes []netip.Prefix) bool {
	for _, p := range prefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

type clientIPContextKey struct{}
type throttleKeyContextKey struct{}

// ClientThrottleKey returns the address to attribute per-client throttling to,
// or "" when the request cannot be attributed to one client: the resolved
// address is invalid (for example a unix-socket peer), is itself one of the
// trusted proxies (an all-trusted chain, a missing or unusable
// X-Forwarded-For), or, with no trusted proxies configured, is a loopback,
// private or link-local peer, almost certainly a reverse proxy or tunnel that
// every client shares. Keying a throttle on any of those would let anyone lock
// everybody out. The answer is also "" for handlers served without
// Middleware.
func ClientThrottleKey(r *http.Request) string {
	value, _ := r.Context().Value(throttleKeyContextKey{}).(string)
	return value
}

// sharedPeer reports an address that, absent configured trusted proxies, is
// presumed to front many clients.
func sharedPeer(ip netip.Addr) bool {
	return !ip.IsValid() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

// ThrottleGroup maps a client address (as ClientThrottleKey returns it) to the
// unit a per-client budget should be charged to. A single IPv6 subscriber is
// routinely handed a whole /64, so per-address keys would let one host rotate
// through 2^64 identities: IPv6 addresses are grouped by /64. IPv4, IPv4-mapped
// IPv6 and anything that is not an address are returned as they are.
func ThrottleGroup(key string) string {
	addr, err := netip.ParseAddr(key)
	if err != nil || !addr.Is6() || addr.Is4In6() {
		return key
	}
	prefix, err := addr.Prefix(64)
	if err != nil {
		return key
	}
	return prefix.String()
}

// ClientIPString returns the resolved peer identity inserted by Middleware.
// It deliberately returns an empty value for handlers served without it.
func ClientIPString(r *http.Request) string {
	value, _ := r.Context().Value(clientIPContextKey{}).(string)
	return value
}

// maxTrackedIPs bounds the per-client table. It is an LRU: when full, the
// least recently used entry is evicted to make room, so a new client is
// always tracked and limited (no fail-open) and nobody is locked out. The
// evicted entry is the one idle the longest, whose bucket is the closest to
// full, so evicting it forgives the least. Every operation is O(1) (plus an
// amortised O(1) drop of fully refilled entries from the cold end).
const maxTrackedIPs = 100_000

// perIPLimiter keys on websecurity.ThrottleGroup (IPv6 grouped by /64), like
// the failed-auth limiter, so one host cannot rotate through its /64.
type perIPLimiter struct {
	mu       sync.Mutex
	rate     rate.Limit
	burst    int
	limiters map[string]*list.Element // value: *ipEntry
	lru      *list.List               // front = most recently used

	evictions uint64 // saturation counter: LRU evictions forced by a full table
	lastWarn  time.Time
	name      string // which budget this is, for the saturation log line
}

type ipEntry struct {
	key     string
	limiter *rate.Limiter
}

func newPerIPLimiter(r rate.Limit, burst int) *perIPLimiter {
	if r <= 0 {
		r = rate.Limit(float64(defaultLoginRate) / 60)
	}
	if burst <= 0 {
		burst = defaultLoginBurst
	}
	return &perIPLimiter{rate: r, burst: burst, limiters: make(map[string]*list.Element), lru: list.New(), name: "http"}
}

func (l *perIPLimiter) allow(ip netip.Addr, now time.Time) (bool, time.Duration) {
	return l.allowGroup(ThrottleGroup(ip.String()), now)
}

// allowGroup charges one request to the already grouped key.
func (l *perIPLimiter) allowGroup(key string, now time.Time) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()

	// Drop fully refilled entries from the cold end: they behave exactly
	// like never-seen clients. Each entry is removed at most once.
	for back := l.lru.Back(); back != nil; back = l.lru.Back() {
		e := back.Value.(*ipEntry)
		if e.limiter.TokensAt(now) < float64(l.burst) {
			break
		}
		l.lru.Remove(back)
		delete(l.limiters, e.key)
	}

	var limiter *rate.Limiter
	if el, ok := l.limiters[key]; ok {
		l.lru.MoveToFront(el)
		limiter = el.Value.(*ipEntry).limiter
	} else {
		if len(l.limiters) >= maxTrackedIPs {
			oldest := l.lru.Back()
			l.lru.Remove(oldest)
			delete(l.limiters, oldest.Value.(*ipEntry).key)
			l.evictions++
			if now.Sub(l.lastWarn) >= time.Minute {
				l.lastWarn = now
				slog.Warn("websecurity: per-client limiter table saturated; evicting least recently used client", "limiter", l.name, "limit", maxTrackedIPs, "evictions", l.evictions)
			}
		}
		limiter = rate.NewLimiter(l.rate, l.burst)
		l.limiters[key] = l.lru.PushFront(&ipEntry{key: key, limiter: limiter})
	}
	reservation := limiter.ReserveN(now, 1)
	if !reservation.OK() {
		return false, time.Minute
	}
	delay := reservation.DelayFrom(now)
	if delay == 0 {
		return true, 0
	}
	reservation.CancelAt(now)
	return false, delay
}

// ClientLimiter is the per-client budget the hub's handlers use for routes the
// Middleware does not budget itself (POST /v1/enroll). It is the same bounded
// LRU table as the Middleware's: when full, the least recently used client is
// evicted, so a new client is always tracked, nobody else's budget is reset,
// and every operation is O(1). Saturation is counted (Evictions) and logged at
// most once a minute. Time is whatever the caller passes: the hub's own clock.
type ClientLimiter struct{ l *perIPLimiter }

// NewClientLimiter builds a budget of burst requests refilling at r per second
// for each client. name only labels the saturation log line.
func NewClientLimiter(name string, r rate.Limit, burst int) *ClientLimiter {
	l := newPerIPLimiter(r, burst)
	l.name = name
	return &ClientLimiter{l: l}
}

// Allow charges one request to key, a client address as ClientThrottleKey
// returns it; IPv6 addresses share one budget per /64 (see ThrottleGroup). It
// reports how long the client should wait when the request is refused.
func (c *ClientLimiter) Allow(key string, now time.Time) (bool, time.Duration) {
	return c.l.allowGroup(ThrottleGroup(key), now)
}

// Evictions is how many clients were evicted because the table was full.
func (c *ClientLimiter) Evictions() uint64 {
	c.l.mu.Lock()
	defer c.l.mu.Unlock()
	return c.l.evictions
}

// forwardingHeaders are the headers a reverse proxy uses to say who the client
// is. Seeing one with no trusted proxy configured means every per-client
// budget is being applied to the proxy's address.
var forwardingHeaders = []string{"X-Forwarded-For", "Forwarded", "X-Real-IP", "CF-Connecting-IP"}

// Middleware applies response headers, cache protection, login/pairing
// throttles, and an Origin/Referer check only to cookie-authenticated writes.
func Middleware(next http.Handler, cfg Config, hasSession func(*http.Request) bool) http.Handler {
	loginLimiter := newPerIPLimiter(cfg.LoginRate, cfg.LoginBurst)
	pairLimiter := newPerIPLimiter(cfg.PairRate, cfg.PairBurst)
	kitRate, kitBurst := cfg.AgentKitRate, cfg.AgentKitBurst
	if kitRate <= 0 {
		kitRate = rate.Limit(float64(defaultAgentKitRate) / 60)
	}
	if kitBurst <= 0 {
		kitBurst = defaultAgentKitBurst
	}
	agentKitLimiter := newPerIPLimiter(kitRate, kitBurst)
	agentKitRoutes := make(map[string]bool)
	for _, route := range agentkit.Routes() {
		agentKitRoutes[route] = true
	}
	now := cfg.now
	if now == nil {
		now = time.Now
	}
	var warnUnconfiguredProxy sync.Once
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded, isForwarded := hasForwardingHeader(r)
		if isForwarded && len(cfg.TrustedProxies) == 0 {
			warnUnconfiguredProxy.Do(func() {
				slog.Warn("websecurity: a request carries a forwarding header ("+forwarded+") but BITACORA_TRUSTED_PROXY_CIDRS is empty: it is ignored, so clients cannot be told apart: login, pairing and download budgets are charged to the proxy's address, and the per-client failed-authentication and enrollment throttles are not applied to them; set BITACORA_TRUSTED_PROXY_CIDRS to the CIDR(s) of your reverse proxy (see docs/setup/alta-de-agentes.md)", "peer", r.RemoteAddr)
			})
		}
		ip := ClientIP(r, cfg.TrustedProxies)
		r = r.WithContext(context.WithValue(r.Context(), clientIPContextKey{}, ip.String()))
		throttleKey := ip.String()
		if !ip.IsValid() || isTrusted(ip, cfg.TrustedProxies) || (len(cfg.TrustedProxies) == 0 && sharedPeer(ip)) {
			throttleKey = ""
		}
		r = r.WithContext(context.WithValue(r.Context(), throttleKeyContextKey{}, throttleKey))
		budgetKey := throttleKey
		if budgetKey == "" && len(cfg.TrustedProxies) == 0 && ip.IsValid() && !isForwarded {
			budgetKey = ip.String()
		}
		r = r.WithContext(context.WithValue(r.Context(), budgetKeyContextKey{}, budgetKey))
		secure := r.TLS != nil || (requestFromTrustedProxy(r, cfg.TrustedProxies) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
		securityHeaders(w, secure)
		if strings.HasPrefix(r.URL.Path, "/auth/") || strings.HasPrefix(r.URL.Path, "/v1/") {
			w.Header().Set("Cache-Control", "no-store")
		}

		var limiter *perIPLimiter
		switch r.URL.Path {
		// The ADR-0025 setup steps share the login budget: they are the
		// other unauthenticated routes that take a secret.
		case "/auth/local/login", "/auth/login", "/auth/setup/begin", "/auth/setup/complete":
			if r.Method == http.MethodPost {
				limiter = loginLimiter
			}
		case "/v1/devices/claim", "/v1/devices/pair":
			if r.Method == http.MethodPost {
				limiter = pairLimiter
			}
		default:
			// Budgeted here rather than in the kit handler because this is
			// where the real client address is known behind a trusted proxy;
			// keyed on the proxy's address, every install would share one
			// budget.
			if agentKitRoutes[r.URL.Path] && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
				limiter = agentKitLimiter
			}
		}
		if limiter != nil {
			if ok, retry := limiter.allow(ip, now()); !ok {
				w.Header().Set("Retry-After", retryAfter(retry))
				slog.Warn("authentication event", "event", "auth_rate_limit", "ip", ip.String(), "path", r.URL.Path)
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}
		}
		if mutation(r.Method) && !hasBearerToken(r) && hasSession != nil && hasSession(r) && !sameOrigin(r, cfg.TrustedProxies) {
			slog.Warn("authentication event", "event", "auth_cross_origin_rejected", "ip", ip.String(), "path", r.URL.Path)
			http.Error(w, "cross-origin request forbidden", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func retryAfter(delay time.Duration) string {
	seconds := int(delay.Seconds())
	if delay%time.Second != 0 {
		seconds++
	}
	if seconds < 1 {
		seconds = 1
	}
	return strconv.Itoa(seconds)
}

func mutation(method string) bool {
	return method == http.MethodPost || method == http.MethodPut || method == http.MethodPatch || method == http.MethodDelete
}

func hasBearerToken(r *http.Request) bool {
	return strings.HasPrefix(strings.ToLower(r.Header.Get("Authorization")), "bearer ")
}

func requestFromTrustedProxy(r *http.Request, trusted []netip.Prefix) bool {
	ip, err := peerAddr(r.RemoteAddr)
	return err == nil && isTrusted(ip, trusted)
}

func sameOrigin(r *http.Request, trusted []netip.Prefix) bool {
	reference := r.Header.Get("Origin")
	if reference == "" {
		reference = r.Referer()
	}
	if reference == "" {
		return false
	}
	u, err := url.Parse(reference)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	host := r.Host
	if requestFromTrustedProxy(r, trusted) {
		if forwardedHost := strings.TrimSpace(r.Header.Get("X-Forwarded-Host")); forwardedHost != "" {
			host = forwardedHost
		}
	}
	return strings.EqualFold(u.Host, host)
}

func securityHeaders(w http.ResponseWriter, secure bool) {
	w.Header().Set("Content-Security-Policy", "default-src 'self'; base-uri 'none'; frame-ancestors 'none'; object-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; font-src 'self'; connect-src 'self'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Permissions-Policy", "geolocation=(), microphone=(), camera=()")
	if secure {
		w.Header().Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
	}
}

// ClientBudgetKey is the address a per-client budget on a route that does not
// authenticate anybody (POST /v1/enroll) is charged to, or "" when the request
// cannot be attributed to one client. It is ClientThrottleKey plus one case: with
// no trusted proxies configured, a loopback, private or link-local peer that sent
// NO forwarding header is a client reaching the hub directly (a LAN host, a
// Docker bridge), so it is budgeted by its own address.
//
// THE RULE: with no trusted proxies configured, a request carrying a forwarding
// header (see forwardingHeaders) from such a peer gets "", that is no per-client
// budget, because the peer is then presumably a proxy shared by everybody and
// charging it would let one stranger exhaust the budget of all. Consequence: a
// direct client escapes its own budget by adding a forwarding header, so that
// budget only protects against accidental floods. Configuring
// BITACORA_TRUSTED_PROXY_CIDRS removes the ambiguity.
func ClientBudgetKey(r *http.Request) string {
	value, _ := r.Context().Value(budgetKeyContextKey{}).(string)
	return value
}

type budgetKeyContextKey struct{}

// hasForwardingHeader reports whether r says a proxy relayed it.
func hasForwardingHeader(r *http.Request) (string, bool) {
	for _, name := range forwardingHeaders {
		if r.Header.Get(name) != "" {
			return name, true
		}
	}
	return "", false
}
