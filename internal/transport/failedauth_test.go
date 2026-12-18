package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func TestFailedAuthLimiterBlocksAfterBurstAndRecovers(t *testing.T) {
	clock := &fakeClock{t: time.Unix(1_700_000_000, 0)}
	l := NewFailedAuthLimiter(3, time.Second)
	l.now = clock.now
	for range 3 {
		if !l.Reserve("1.2.3.4") {
			t.Fatal("blocked before the burst was spent")
		}
	}
	if l.Reserve("1.2.3.4") {
		t.Fatal("allowed after the burst of failures")
	}
	if !l.Reserve("5.6.7.8") {
		t.Fatal("another address must keep its own budget")
	}
	if l.RetryAfter("1.2.3.4") <= 0 {
		t.Fatal("RetryAfter must be positive while blocked")
	}
	clock.t = clock.t.Add(1100 * time.Millisecond)
	if !l.Reserve("1.2.3.4") {
		t.Fatal("budget did not refill")
	}
}

func TestFailedAuthLimiterReservationIsAtomicUnderConcurrency(t *testing.T) {
	l := NewFailedAuthLimiter(5, time.Hour)
	var granted atomic.Int32
	var wg sync.WaitGroup
	for range 200 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.Reserve("1.2.3.4") {
				granted.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := granted.Load(); got != 5 {
		t.Fatalf("%d concurrent reservations granted, want exactly the burst of 5", got)
	}
}

func TestFailedAuthLimiterRefundRestoresTheUnit(t *testing.T) {
	l := NewFailedAuthLimiter(1, time.Hour)
	if !l.Reserve("1.2.3.4") {
		t.Fatal("first reservation refused")
	}
	if l.Reserve("1.2.3.4") {
		t.Fatal("budget should be spent")
	}
	l.Refund("1.2.3.4")
	if !l.Reserve("1.2.3.4") {
		t.Fatal("refund did not restore the unit")
	}
}

func TestFailedAuthLimiterKeysIPv6ByItsSlash64(t *testing.T) {
	l := NewFailedAuthLimiter(2, time.Hour)
	l.Reserve("2001:db8:1:2::1")
	l.Reserve("2001:db8:1:2:aaaa:bbbb:cccc:dddd")
	if l.Reserve("2001:db8:1:2::99") {
		t.Fatal("addresses in one /64 must share a budget")
	}
	if !l.Reserve("2001:db8:1:3::1") {
		t.Fatal("a different /64 must have its own budget")
	}
	// IPv4 keys are untouched.
	l.Reserve("203.0.113.1")
	l.Reserve("203.0.113.1")
	if l.Reserve("203.0.113.1") || !l.Reserve("203.0.113.2") {
		t.Fatal("IPv4 addresses must be keyed individually")
	}
}

func TestFailedAuthLimiterTableIsBounded(t *testing.T) {
	l := NewFailedAuthLimiter(2, time.Hour)
	for i := range maxFailedAuthTracked + 500 {
		l.Reserve(string(rune('a'+i%26)) + strings.Repeat("x", i%7) + time.Duration(i).String())
	}
	if len(l.clients) > maxFailedAuthTracked {
		t.Fatalf("tracked %d addresses, cap is %d", len(l.clients), maxFailedAuthTracked)
	}
}

func ingestRequest(token string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "/v1/ingest", strings.NewReader(""))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func TestIngestRefusesAClientAddressThatKeepsFailingAuthentication(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "good-token"); err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Tokens:      tokens,
		Idempotency: NewMemoryIdempotencyStore(),
		Receiver:    &recordingReceiver{},
		ClientAddr:  func(r *http.Request) string { return r.Header.Get("X-Test-Client") },
		FailedAuth:  NewFailedAuthLimiter(2, time.Hour),
	}
	do := func(client, token string) int {
		req := ingestRequest(token)
		req.Header.Set("X-Test-Client", client)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	for range 2 {
		if code := do("9.9.9.9", "bad"); code != http.StatusUnauthorized {
			t.Fatalf("failed attempt status = %d, want 401", code)
		}
	}
	if code := do("9.9.9.9", "bad"); code != http.StatusTooManyRequests {
		t.Fatalf("attempt past the failure budget status = %d, want 429", code)
	}
	// Refused before any Argon2id work, even for a token that would verify.
	if code := do("9.9.9.9", "good-token"); code != http.StatusTooManyRequests {
		t.Fatalf("blocked address with a good token status = %d, want 429", code)
	}
	// Other addresses are unaffected, and successes refund their unit.
	for range 5 {
		if code := do("8.8.8.8", "good-token"); code == http.StatusTooManyRequests || code == http.StatusUnauthorized {
			t.Fatalf("clean address status = %d", code)
		}
	}
}

func TestIngestAnswers503WhenTokenVerificationIsSaturated(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "good-token"); err != nil {
		t.Fatal(err)
	}
	orig := agentVerifier
	agentVerifier = newVerifyGate(1, 20*time.Millisecond)
	defer func() { agentVerifier = orig }()
	_ = agentVerifier.acquire(t.Context())

	srv := &Server{Tokens: tokens, Idempotency: NewMemoryIdempotencyStore(), Receiver: &recordingReceiver{},
		ClientAddr: func(*http.Request) string { return "9.9.9.9" }, FailedAuth: NewFailedAuthLimiter(1, time.Hour)}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, ingestRequest("good-token"))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("status = %d, Retry-After = %q; want 503 with Retry-After", rec.Code, rec.Header().Get("Retry-After"))
	}
	// Being busy says nothing about the client: it must not keep budget spent.
	if !srv.FailedAuth.Reserve("9.9.9.9") {
		t.Fatal("a saturated verifier was counted as a failed authentication")
	}
}

// Parallel bad requests must not be able to exceed the budget by all passing
// the check before any of them records its failure.
func TestIngestFailedAuthBudgetHoldsUnderParallelRequests(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "good-token"); err != nil {
		t.Fatal(err)
	}
	var verified atomic.Int32
	orig := deriveArgon2id
	deriveArgon2id = func(p, s []byte, tm, m uint32, th uint8, k uint32) []byte {
		verified.Add(1)
		time.Sleep(30 * time.Millisecond) // widen the window a racy implementation would lose
		return orig(p, s, tm, m, th, k)
	}
	defer func() { deriveArgon2id = orig }()
	srv := &Server{Tokens: tokens, Idempotency: NewMemoryIdempotencyStore(), Receiver: &recordingReceiver{},
		ClientAddr: func(*http.Request) string { return "9.9.9.9" }, FailedAuth: NewFailedAuthLimiter(3, time.Hour)}
	var wg sync.WaitGroup
	for range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			srv.Handler().ServeHTTP(httptest.NewRecorder(), ingestRequest("bad"))
		}()
	}
	wg.Wait()
	if got := verified.Load(); got > 3 {
		t.Fatalf("%d verifications ran for a budget of 3 failures", got)
	}
}

// Cancelling after Argon2id work has already run must not buy the unit back,
// or a client could get verification work for free by hanging up mid-scan.
func TestIngestDoesNotRefundWhenCancelledAfterAComparisonCompleted(t *testing.T) {
	tokens := NewMemoryTokenStore()
	for _, id := range []string{"host-a", "host-b"} {
		if err := tokens.AddToken(id, "token-"+id); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	orig := deriveArgon2id
	deriveArgon2id = func(p, s []byte, tm, m uint32, th uint8, k uint32) []byte {
		defer cancel() // the client hangs up once the first comparison ran
		return orig(p, s, tm, m, th, k)
	}
	defer func() { deriveArgon2id = orig }()

	srv := &Server{Tokens: tokens, Idempotency: NewMemoryIdempotencyStore(), Receiver: &recordingReceiver{},
		ClientAddr: func(*http.Request) string { return "9.9.9.9" }, FailedAuth: NewFailedAuthLimiter(1, time.Hour)}
	srv.Handler().ServeHTTP(httptest.NewRecorder(), ingestRequest("bad").WithContext(ctx))
	if srv.FailedAuth.Reserve("9.9.9.9") {
		t.Fatal("a request cancelled after a completed comparison was refunded")
	}
}
