package hubapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/internal/websecurity"
)

// budgetClock is a settable clock for the POST /v1/enroll budget. The budget
// refills one attempt every two seconds, so any test that asserts a 429 on
// the wall clock is really asserting that the machine was fast: a slow or
// loaded run (-race on a CI runner) legitimately hands the client a token back.
type budgetClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *budgetClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *budgetClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// freezeEnrollBudget stops the enrollment budget's clock: no attempt is
// refilled until the test advances it.
func freezeEnrollBudget(srv *Server) *budgetClock {
	clock := &budgetClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	srv.enrollBudgetClock = clock.Now
	return clock
}

// enrollFrom posts to /v1/enroll as if the socket peer were remote.
func enrollFrom(srv http.Handler, remote, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/enroll", strings.NewReader(body))
	req.RemoteAddr = remote
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	return rec
}

func issueCode(t *testing.T, srv *Server) string {
	t.Helper()
	created := post(t, srv, "/v1/enrollments", asOperator, `{"name":"vps"}`)
	var issued CreateEnrollmentResponse
	if err := json.NewDecoder(created.Body).Decode(&issued); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	return issued.Code
}

// An operator pasting the install command on ten servers at once, all behind
// one address, must not be turned away by the budget: the budget exists to
// stop guessing, and a 160-bit code is not guessable at any rate.
func TestEnrollBudgetCoversTenServersEnrollingAtOnceFromOneAddress(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	codes := make([]string, 10)
	for i := range codes {
		codes[i] = issueCode(t, srv)
	}
	for i, code := range codes {
		rec := enrollFrom(srv.Handler(), "203.0.113.50:4000", `{"code":"`+code+`"}`, nil)
		if rec.Code != http.StatusCreated {
			t.Fatalf("server %d of 10: status = %d (body %q), want %d", i+1, rec.Code, rec.Body.String(), http.StatusCreated)
		}
	}
}

// A refused attempt tells the client when to come back: the agent honours it.
func TestEnrollRateLimitAnswersWithRetryAfter(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	var last *httptest.ResponseRecorder
	for range enrollBurst + 1 {
		last = enrollFrom(srv.Handler(), "203.0.113.7:1", `{"code":"guess"}`, nil)
	}
	if last.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", last.Code)
	}
	seconds, err := strconv.Atoi(last.Header().Get("Retry-After"))
	if err != nil || seconds < 1 {
		t.Fatalf("Retry-After = %q, want a positive number of seconds", last.Header().Get("Retry-After"))
	}
}

// The budget is charged to the client the hub resolved (Server.ClientAddr),
// not to the socket peer: behind a proxy every client shares the peer.
func TestEnrollBudgetIsChargedToTheResolvedClientNotThePeer(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	srv.ClientAddr = func(r *http.Request) string { return r.Header.Get("X-Test-Client") }
	proxy := "10.0.0.5:4242"

	for range enrollBurst + 2 {
		enrollFrom(srv.Handler(), proxy, `{"code":"guess"}`, map[string]string{"X-Test-Client": "203.0.113.7"})
	}
	if rec := enrollFrom(srv.Handler(), proxy, `{"code":"guess"}`, map[string]string{"X-Test-Client": "203.0.113.7"}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the noisy client: status = %d, want 429", rec.Code)
	}
	code := issueCode(t, srv)
	rec := enrollFrom(srv.Handler(), proxy, `{"code":"`+code+`"}`, map[string]string{"X-Test-Client": "198.51.100.9"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("another client behind the same proxy: status = %d (body %q), want %d", rec.Code, rec.Body.String(), http.StatusCreated)
	}
}

// When the request cannot be attributed to one client (a shared proxy that
// is not configured as trusted), a per-address budget would be one budget for
// everybody: one stranger could lock the route for all. It is not applied.
func TestEnrollIsNotThrottledOnAnAddressSharedByEveryone(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	srv.ClientAddr = func(*http.Request) string { return "" }

	for i := range 10 * enrollBurst {
		if rec := enrollFrom(srv.Handler(), "10.0.0.5:1", `{"code":"guess"}`, nil); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d was throttled on an unattributable address", i+1)
		}
	}
	code := issueCode(t, srv)
	if rec := enrollFrom(srv.Handler(), "10.0.0.5:1", `{"code":"`+code+`"}`, nil); rec.Code != http.StatusCreated {
		t.Fatalf("a real enrollment after the junk: status = %d (body %q)", rec.Code, rec.Body.String())
	}
}

// A full table evicts its least recently used entry rather than resetting all
// budgets. An active exhausted client stays limited, while an idle exhausted
// client is forgiven when evicted: this is the documented LRU trade-off.
func TestEnrollSaturatedBudgetKeepsActiveClientAndEvictsIdleClient(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	handler := srv.Handler()
	active, idle := "203.0.113.7:1", "203.0.113.8:1"
	for _, source := range []string{active, idle} {
		for range enrollBurst {
			enrollFrom(handler, source, `{"code":"guess"}`, nil)
		}
		if rec := enrollFrom(handler, source, `{"code":"guess"}`, nil); rec.Code != http.StatusTooManyRequests {
			t.Fatalf("setup: exhausted source %s got %d, want 429", source, rec.Code)
		}
	}

	// Exceed the production capacity with distinct IPv4 sources. Keeping the
	// active source hot makes a wholesale reset observable as a non-429.
	const productionCapacity = 100_000
	for i := range productionCapacity {
		peer := fmt.Sprintf("10.%d.%d.%d:1", i>>16&255, i>>8&255, i&255)
		if rec := enrollFrom(handler, peer, `{"code":"guess"}`, nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("flood source %d: status = %d, want 401", i, rec.Code)
		}
		if i%1000 == 0 {
			if rec := enrollFrom(handler, active, `{"code":"guess"}`, nil); rec.Code != http.StatusTooManyRequests {
				t.Fatalf("active exhausted source after %d flood requests: status = %d, want 429", i+1, rec.Code)
			}
		}
	}
	if evictions := srv.enrollLimiter().Evictions(); evictions == 0 {
		t.Fatal("flood did not saturate the enrollment budget table")
	}
	if rec := enrollFrom(handler, active, `{"code":"guess"}`, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("active exhausted source after saturation: status = %d, want 429", rec.Code)
	}
	if rec := enrollFrom(handler, idle, `{"code":"guess"}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("idle exhausted source after saturation: status = %d, want 401 after LRU eviction", rec.Code)
	}
}

// The budget refills on the hub's clock: an exhausted source is let back in
// once enough time has passed, and not before. This is what makes freezing
// the clock in the other tests meaningful.
func TestEnrollBudgetRefillsOnTheBudgetClock(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	clock := freezeEnrollBudget(srv)
	source := "203.0.113.7:1"
	for range enrollBurst {
		enrollFrom(srv.Handler(), source, `{"code":"guess"}`, nil)
	}
	if rec := enrollFrom(srv.Handler(), source, `{"code":"guess"}`, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("exhausted source: status = %d, want 429", rec.Code)
	}
	clock.Advance(time.Second)
	if rec := enrollFrom(srv.Handler(), source, `{"code":"guess"}`, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("after half a refill interval: status = %d, want 429", rec.Code)
	}
	clock.Advance(time.Second)
	if rec := enrollFrom(srv.Handler(), source, `{"code":"guess"}`, nil); rec.Code == http.StatusTooManyRequests {
		t.Fatal("after a full refill interval the source is still refused: the budget does not read its clock")
	}
}

// End to end with the real middleware and the hub's own wiring: trusted
// proxies configured, and the header honoured only from them.
func TestEnrollBehindATrustedProxyOnlyChargesTheOffender(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	srv.EnrollClientAddr = websecurity.ClientBudgetKey
	handler := websecurity.Middleware(srv.Handler(), websecurity.Config{
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	}, nil)
	proxy := "10.0.0.5:4242"

	for range 3 * enrollBurst {
		enrollFrom(handler, proxy, `{"code":"guess"}`, map[string]string{"X-Forwarded-For": "203.0.113.7"})
	}
	if rec := enrollFrom(handler, proxy, `{"code":"guess"}`, map[string]string{"X-Forwarded-For": "203.0.113.7"}); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("the offender: status = %d, want 429", rec.Code)
	}
	// A forged left-most entry does not buy a fresh budget: the walk starts
	// from the right and stops at the address the proxy observed.
	forged := map[string]string{"X-Forwarded-For": "1.2.3.4, 203.0.113.7"}
	if rec := enrollFrom(handler, proxy, `{"code":"guess"}`, forged); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("forged left-most entry: status = %d, want 429", rec.Code)
	}
	code := issueCode(t, srv)
	rec := enrollFrom(handler, proxy, `{"code":"`+code+`"}`, map[string]string{"X-Forwarded-For": "198.51.100.9"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("an honest client behind the same proxy: status = %d (body %q), want %d", rec.Code, rec.Body.String(), http.StatusCreated)
	}
}

// The header from a peer that is not a trusted proxy is ignored, or anyone
// could mint a fresh budget per request.
func TestEnrollIgnoresForwardingHeadersFromAnUntrustedPeer(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	srv.EnrollClientAddr = websecurity.ClientBudgetKey
	handler := websecurity.Middleware(srv.Handler(), websecurity.Config{
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")},
	}, nil)

	limited := false
	for i := range 3 * enrollBurst {
		rec := enrollFrom(handler, "198.51.100.77:1", `{"code":"guess"}`, map[string]string{"X-Forwarded-For": fmt.Sprintf("203.0.113.%d", i+1)})
		limited = limited || rec.Code == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("rotating X-Forwarded-For from an untrusted peer kept getting fresh budgets")
	}
}

// With nothing configured, a private or loopback peer is presumed to be a
// proxy: the hub does not budget it as one client.
func TestEnrollWithoutTrustedProxiesDoesNotBudgetAPrivatePeer(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	srv.EnrollClientAddr = websecurity.ClientBudgetKey
	handler := websecurity.Middleware(srv.Handler(), websecurity.Config{}, nil)
	for i := range 5 * enrollBurst {
		if rec := enrollFrom(handler, "172.18.0.2:1", `{"code":"guess"}`, map[string]string{"X-Forwarded-For": "203.0.113.7"}); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d throttled", i+1)
		}
	}
}

// The agent retries a busy 503 and gives up at once on "not configured": the
// two must be told apart on the wire.
func TestEnrollNotConfiguredIsDistinguishableFromBusy(t *testing.T) {
	srv := &Server{Devices: NewDeviceTokenStore()}
	rec := post(t, srv, "/v1/enroll", "", `{"code":"x"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"`+EnrollErrorNotConfigured+`"`) {
		t.Fatalf("not configured: status = %d body = %q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Retry-After") != "" {
		t.Fatal("a permanent 503 must not invite a retry")
	}
	rec = httptest.NewRecorder()
	writeVerifierBusy(rec)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || strings.Contains(rec.Body.String(), EnrollErrorNotConfigured) {
		t.Fatalf("busy: status = %d headers = %v body = %q", rec.Code, rec.Header(), rec.Body.String())
	}
}

// A client reaching the hub directly on a private network (a LAN host, a
// Docker bridge) is still budgeted by its own address when nothing is
// configured: only a forwarding header, which says a proxy is in front, makes
// the peer unattributable.
func TestEnrollBudgetsADirectPrivatePeerByItsOwnAddress(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	srv.EnrollClientAddr = websecurity.ClientBudgetKey
	handler := websecurity.Middleware(srv.Handler(), websecurity.Config{}, nil)

	for range enrollBurst + 1 {
		enrollFrom(handler, "192.168.1.5:1000", `{"code":"guess"}`, nil)
	}
	if rec := enrollFrom(handler, "192.168.1.5:2000", `{"code":"guess"}`, nil); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("a flooding LAN host: status = %d, want 429", rec.Code)
	}
	code := issueCode(t, srv)
	if rec := enrollFrom(handler, "192.168.1.6:1000", `{"code":"`+code+`"}`, nil); rec.Code != http.StatusCreated {
		t.Fatalf("another LAN host: status = %d (body %q), want %d", rec.Code, rec.Body.String(), http.StatusCreated)
	}
}

// The rule that remains: a forwarding header from an unconfigured private peer
// means a proxy fronts everybody, so no per-client budget is applied. This also
// means a direct client can escape its own budget by adding a header.
func TestEnrollDoesNotBudgetAForwardedRequestFromAnUnconfiguredPrivatePeer(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	srv.EnrollClientAddr = websecurity.ClientBudgetKey
	handler := websecurity.Middleware(srv.Handler(), websecurity.Config{}, nil)
	for i := range 5 * enrollBurst {
		if rec := enrollFrom(handler, "192.168.1.5:1", `{"code":"guess"}`, map[string]string{"X-Forwarded-For": "203.0.113.7"}); rec.Code == http.StatusTooManyRequests {
			t.Fatalf("attempt %d throttled", i+1)
		}
	}
}

// The hub's own busy answers carry stable machine codes, so a client can tell
// them from a 429/503 a proxy or CDN emits on its own (which may follow a
// commit).
func TestEnrollBusyAnswersCarryStableCodes(t *testing.T) {
	srv, _, enrollments, _ := newEnrollmentServer(t)
	enrollments.redeemErr = transport.ErrVerifierBusy
	rec := post(t, srv, "/v1/enroll", "", `{"code":"x"}`)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"`+EnrollErrorVerifierBusy+`"`) || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("saturated verifier: status = %d headers = %v body = %q", rec.Code, rec.Header(), rec.Body.String())
	}

	srv, _, _, _ = newEnrollmentServer(t)
	freezeEnrollBudget(srv)
	var last *httptest.ResponseRecorder
	for range enrollBurst + 1 {
		last = enrollFrom(srv.Handler(), "203.0.113.7:1", `{"code":"guess"}`, nil)
	}
	if last.Code != http.StatusTooManyRequests || !strings.Contains(last.Body.String(), `"code":"`+EnrollErrorRateLimited+`"`) {
		t.Fatalf("rate limit: status = %d body = %q", last.Code, last.Body.String())
	}
}
