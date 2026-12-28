package sqlitetokenstore

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/transport"
)

func enrollGeneric(store *Store, code, host string) (transport.EnrolledHost, error) {
	return store.EnrollHost(context.Background(), transport.EnrollmentRequest{Code: code, PresentedHostID: host, NewHostID: "01JGENERATED", Token: "tok-" + host})
}

// maxBusyAttempts bounds how often a racing request is repeated after the
// Argon2id gate refused it; each attempt already waited for a slot.
const maxBusyAttempts = 50

// enrollAnswered is EnrollHost for requests that race on one code. A refusal
// because every Argon2id slot was taken (transport.ErrVerifierBusy) is not an
// answer: it says nothing about the code or the host, and it is returned while
// the code is still being looked up, before anything can spend it (the test
// below that cancels the verification proves it stays unspent). Such a request
// is repeated, so every request ends with a definitive answer and the
// invariants under test are about answers only. The slots are a process-wide
// gate with a wall-clock wait, so on a slow or loaded machine (-race, a busy CI
// runner) some of N parallel requests are refused whatever N is.
func enrollAnswered(ctx context.Context, store *Store, req transport.EnrollmentRequest, busy *atomic.Int64) (transport.EnrolledHost, error) {
	for attempt := 0; ; attempt++ {
		host, err := store.EnrollHost(ctx, req)
		if !errors.Is(err, transport.ErrVerifierBusy) || attempt == maxBusyAttempts {
			return host, err
		}
		busy.Add(1)
	}
}

// gather makes the racing requests meet: each blocks in its HostExists
// callback, which runs after the code was verified and before it is spent,
// until n distinct hosts are all there. Then they all try to spend the code at
// once, which is the race under test, whatever the speed of the machine and
// whichever requests had to be repeated after a saturated gate. The wait is a
// guard against a hang (a request that never arrives fails the test), not a
// way to order anything.
type gather struct {
	n     int
	mu    sync.Mutex
	seen  map[string]bool
	ready chan struct{}
}

func newGather(n int) *gather {
	return &gather{n: n, seen: map[string]bool{}, ready: make(chan struct{})}
}

func (g *gather) arrive(t *testing.T, host string) {
	g.mu.Lock()
	g.seen[host] = true
	if len(g.seen) == g.n {
		select {
		case <-g.ready:
		default:
			close(g.ready)
		}
	}
	g.mu.Unlock()
	select {
	case <-g.ready:
	case <-time.After(time.Minute):
		t.Errorf("only %d of %d requests reached the code before it was spent", len(g.seen), g.n)
	}
}

func TestEnrollHostReturnsTheIntentTheCodeWasCreatedWith(t *testing.T) {
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := newClockedStore(t, &now)
	ctx := context.Background()

	if err := store.CreateEnrollmentCode(ctx, "plain-code-aaaaaaaaaaaaaaaa", transport.EnrollmentCode{Label: "vps-berlin", ExpectedHostID: "01JABCDEF", ExpiresAt: now.Add(15 * time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}
	got, err := store.EnrollHost(ctx, transport.EnrollmentRequest{Code: "plain-code-aaaaaaaaaaaaaaaa", Token: "tok"})
	if err != nil {
		t.Fatalf("enrolling: %v", err)
	}
	if got.Label != "vps-berlin" || got.HostID != "01JABCDEF" || !got.Bound {
		t.Fatalf("got %+v, want the label, the pinned host and Bound", got)
	}
}

// Single use is the property that makes a leaked code worth little.
func TestEnrollHostConsumesTheCode(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if err := store.CreateEnrollmentCode(ctx, "plain-code-aaaaaaaaaaaaaaaa", transport.EnrollmentCode{Label: "vps", ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}
	if _, err := enrollGeneric(store, "plain-code-aaaaaaaaaaaaaaaa", "01JONE"); err != nil {
		t.Fatalf("first redemption: %v", err)
	}
	if _, err := enrollGeneric(store, "plain-code-aaaaaaaaaaaaaaaa", "01JTWO"); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("second redemption err = %v, want ErrEnrollmentRejected", err)
	}
}

// Two agents (or an agent and someone who copied the code) redeeming at once
// must not both receive a credential.
func TestEnrollHostIsSingleUseUnderConcurrency(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if err := store.CreateEnrollmentCode(ctx, "plain-code-aaaaaaaaaaaaaaaa", transport.EnrollmentCode{Label: "vps", ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}

	const racers = 4
	var (
		wg        sync.WaitGroup
		mu        sync.Mutex
		successes int
	)
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := enrollGeneric(store, "plain-code-aaaaaaaaaaaaaaaa", fmt.Sprintf("01JHOST%d", i)); err == nil {
				mu.Lock()
				successes++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if successes != 1 {
		t.Fatalf("%d of %d concurrent redemptions succeeded, want exactly 1", successes, racers)
	}
}

func TestEnrollHostRefusesAnExpiredCode(t *testing.T) {
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := newClockedStore(t, &now)
	if err := store.CreateEnrollmentCode(context.Background(), "plain-code-aaaaaaaaaaaaaaaa", transport.EnrollmentCode{Label: "vps", ExpiresAt: now.Add(15 * time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}
	now = now.Add(16 * time.Minute)
	if _, err := enrollGeneric(store, "plain-code-aaaaaaaaaaaaaaaa", "01JHOST"); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("an expired code was redeemed: %v", err)
	}
}

// An unknown code, an expired one and a consumed one are the same answer.
func TestEnrollHostRefusesAnUnknownCodeWithoutDetail(t *testing.T) {
	store, _ := newTestStore(t)
	if _, err := enrollGeneric(store, "never-created", "01JHOST"); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("err = %v, want ErrEnrollmentRejected", err)
	}
}

func TestCreateEnrollmentCodeRequiresAnExpiry(t *testing.T) {
	store, _ := newTestStore(t)
	if err := store.CreateEnrollmentCode(context.Background(), "plain-code-aaaaaaaaaaaaaaaa", transport.EnrollmentCode{Label: "vps"}); err == nil {
		t.Fatal("a code with no expiry was accepted")
	}
}

func TestPendingEnrollmentCodesCountsOnlyRedeemableOnes(t *testing.T) {
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := newClockedStore(t, &now)
	ctx := context.Background()

	for _, code := range []struct {
		plaintext string
		expires   time.Time
	}{
		{"live-aaaaaaaaaaaaaaaaaaaaaa", now.Add(15 * time.Minute)},
		{"stale-aaaaaaaaaaaaaaaaaaaaa", now.Add(time.Minute)},
		{"used-aaaaaaaaaaaaaaaaaaaaaa", now.Add(15 * time.Minute)},
	} {
		if err := store.CreateEnrollmentCode(ctx, code.plaintext, transport.EnrollmentCode{Label: "vps", ExpiresAt: code.expires}); err != nil {
			t.Fatalf("creating %s: %v", code.plaintext, err)
		}
	}
	if _, err := enrollGeneric(store, "used-aaaaaaaaaaaaaaaaaaaaaa", "01JUSED"); err != nil {
		t.Fatalf("redeeming: %v", err)
	}

	now = now.Add(2 * time.Minute)
	pending, err := store.PendingEnrollmentCodes(ctx)
	if err != nil {
		t.Fatalf("counting: %v", err)
	}
	if pending != 1 {
		t.Fatalf("pending = %d, want 1 (one live, one expired, one consumed)", pending)
	}
}

func TestEnrollHostIsAtomicWhenTheNewCredentialCannotBeStored(t *testing.T) {
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := newClockedStore(t, &now)
	ctx := context.Background()

	if _, err := store.AddLabeledToken(ctx, "01JHOST", "old", "old-token"); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	if err := store.CreateEnrollmentCode(ctx, "bound-aaaaaaaaaaaaaaaaaaaaa", transport.EnrollmentCode{ExpectedHostID: "01JHOST", ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}
	// Make the INSERT of the replacement fail after the revocation ran.
	if _, err := store.db.Exec(`CREATE TRIGGER refuse_new BEFORE INSERT ON ingest_tokens WHEN NEW.token_hash != '' BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatalf("creating trigger: %v", err)
	}

	_, err := store.EnrollHost(ctx, transport.EnrollmentRequest{Code: "bound-aaaaaaaaaaaaaaaaaaaaa", Token: "new-token"})
	if err == nil {
		t.Fatal("EnrollHost succeeded although the credential could not be stored")
	}
	if host, ok, lookupErr := store.Lookup(ctx, "old-token"); lookupErr != nil || !ok || host != "01JHOST" {
		t.Fatalf("the old credential was revoked by a failed replacement: host=%q ok=%v err=%v", host, ok, lookupErr)
	}
	pending, err := store.PendingEnrollmentCodes(ctx)
	if err != nil || pending != 1 {
		t.Fatalf("pending codes = %d (err %v), want the code to survive a failed enrollment", pending, err)
	}
}

func TestEnrollHostRefusesAnExistingHostAndConsumesTheCode(t *testing.T) {
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := newClockedStore(t, &now)
	ctx := context.Background()

	if _, err := store.AddLabeledToken(ctx, "01JHOST", "old", "old-token"); err != nil {
		t.Fatalf("seeding: %v", err)
	}
	if _, err := store.RevokeHostTokens(ctx, "01JHOST"); err != nil {
		t.Fatalf("revoking: %v", err)
	}
	if err := store.CreateEnrollmentCode(ctx, "generic-aaaaaaaaaaaaaaaaaaa", transport.EnrollmentCode{ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}

	// In-transaction path: the token store knows the host.
	_, err := store.EnrollHost(ctx, transport.EnrollmentRequest{Code: "generic-aaaaaaaaaaaaaaaaaaa", PresentedHostID: "01JHOST", Token: "new-token"})
	if !errors.Is(err, transport.ErrHostAlreadyEnrolled) {
		t.Fatalf("err = %v, want ErrHostAlreadyEnrolled (a revoked host still exists)", err)
	}
	if tokens, _ := store.ListTokens(ctx); len(tokens) != 1 {
		t.Fatalf("tokens = %d, want 1", len(tokens))
	}
	if pending, _ := store.PendingEnrollmentCodes(ctx); pending != 0 {
		t.Fatalf("pending codes = %d, want 0: a refusal spends the code", pending)
	}
	if _, err := enrollGeneric(store, "generic-aaaaaaaaaaaaaaaaaaa", "01JOTHER"); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("reusing the code err = %v, want ErrEnrollmentRejected", err)
	}
}

func TestEnrollHostConsumesTheCodeWhenTheHostCallbackSaysTheHostExists(t *testing.T) {
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := newClockedStore(t, &now)
	ctx := context.Background()
	if err := store.CreateEnrollmentCode(ctx, "generic-aaaaaaaaaaaaaaaaaaa", transport.EnrollmentCode{ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}
	_, err := store.EnrollHost(ctx, transport.EnrollmentRequest{
		Code: "generic-aaaaaaaaaaaaaaaaaaa", PresentedHostID: "01JHOST", Token: "t",
		HostExists: func(context.Context, string) (bool, error) { return true, nil },
	})
	if !errors.Is(err, transport.ErrHostAlreadyEnrolled) {
		t.Fatalf("err = %v, want ErrHostAlreadyEnrolled", err)
	}
	if _, err := enrollGeneric(store, "generic-aaaaaaaaaaaaaaaaaaa", "01JOTHER"); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("reusing the code err = %v, want ErrEnrollmentRejected", err)
	}
	if tokens, _ := store.ListTokens(ctx); len(tokens) != 0 {
		t.Fatalf("tokens = %d, want 0", len(tokens))
	}
}

func TestEnrollHostFailsClosedWhenTheHostLookupFails(t *testing.T) {
	now := time.Date(2026, 11, 18, 10, 0, 0, 0, time.UTC)
	store := newClockedStore(t, &now)
	ctx := context.Background()
	if err := store.CreateEnrollmentCode(ctx, "generic-aaaaaaaaaaaaaaaaaaa", transport.EnrollmentCode{ExpiresAt: now.Add(time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}

	_, err := store.EnrollHost(ctx, transport.EnrollmentRequest{
		Code: "generic-aaaaaaaaaaaaaaaaaaa", PresentedHostID: "01JHOST", Token: "token",
		HostExists: func(context.Context, string) (bool, error) { return false, errors.New("host table unavailable") },
	})
	if err == nil || errors.Is(err, transport.ErrHostAlreadyEnrolled) {
		t.Fatalf("err = %v, want a store failure", err)
	}
	if tokens, _ := store.ListTokens(ctx); len(tokens) != 0 {
		t.Fatalf("a credential was written although existence could not be established: %d", len(tokens))
	}
}

// One valid code must give one existence answer, however many requests race
// with it: only the request that actually spent the code may say "exists".
func TestEnrollHostGivesOneExistenceAnswerPerCodeUnderConcurrency(t *testing.T) {
	// Real Argon2id is covered by the other tests; here it would only make the
	// racers wait on the process-wide verification gate.
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	ctx := context.Background()
	if err := store.CreateEnrollmentCode(ctx, "generic-aaaaaaaaaaaaaaaaaaa", transport.EnrollmentCode{ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}

	const racers = 8
	var busy atomic.Int64
	meet := newGather(racers)
	errs := make([]error, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = enrollAnswered(ctx, store, transport.EnrollmentRequest{
				Code: "generic-aaaaaaaaaaaaaaaaaaa", PresentedHostID: fmt.Sprintf("01JRELATIONAL%d", i), Token: "t",
				HostExists: func(_ context.Context, host string) (bool, error) { meet.arrive(t, host); return true, nil },
			}, &busy)
		}()
	}
	close(start)
	wg.Wait()

	exists, rejected := 0, 0
	for _, err := range errs {
		switch {
		case errors.Is(err, transport.ErrHostAlreadyEnrolled):
			exists++
		case errors.Is(err, transport.ErrEnrollmentRejected):
			rejected++
		}
	}
	if exists != 1 || rejected != racers-1 {
		t.Fatalf("errors = %v, want exactly one ErrHostAlreadyEnrolled and %d ErrEnrollmentRejected (%d repeated after a saturated gate)", errs, racers-1, busy.Load())
	}
	// The one that answered "exists" spent the code; a refusal for saturation
	// that had spent it would have left nobody to say so.
	if pending, _ := store.PendingEnrollmentCodes(ctx); pending != 0 {
		t.Fatalf("pending codes = %d, want the code spent", pending)
	}
	t.Logf("%d request(s) repeated after a saturated gate", busy.Load())
}

// Mixes both refusal paths on one valid code: hosts that only the callback
// knows, and hosts the token store knows (so the callback says "no" and the
// refusal comes from the NOT EXISTS insert). Whatever the interleaving, one
// code gives at most one existence answer and writes no token.
func TestEnrollHostGivesOneExistenceAnswerAcrossBothRefusalPaths(t *testing.T) {
	transport.UseCheapHashingForTests(t) // see the test above
	store, _ := newTestStore(t)
	ctx := context.Background()
	const racers = 12
	for i := range racers {
		if i%2 == 1 {
			if _, err := store.AddLabeledToken(ctx, fmt.Sprintf("01JTOKENHOST%d", i), "seed", fmt.Sprintf("seed-%d", i)); err != nil {
				t.Fatalf("seeding: %v", err)
			}
		}
	}
	seeded, _ := store.ListTokens(ctx)
	if err := store.CreateEnrollmentCode(ctx, "generic-aaaaaaaaaaaaaaaaaaa", transport.EnrollmentCode{ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}

	var busy atomic.Int64
	meet := newGather(racers)
	errs := make([]error, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			host, inCallback := fmt.Sprintf("01JTOKENHOST%d", i), false
			if i%2 == 0 {
				host, inCallback = fmt.Sprintf("01JCALLBACKHOST%d", i), true
			}
			_, errs[i] = enrollAnswered(ctx, store, transport.EnrollmentRequest{
				Code: "generic-aaaaaaaaaaaaaaaaaaa", PresentedHostID: host, Token: "t",
				HostExists: func(_ context.Context, host string) (bool, error) { meet.arrive(t, host); return inCallback, nil },
			}, &busy)
		}()
	}
	close(start)
	wg.Wait()

	exists, rejected := 0, 0
	for _, err := range errs {
		switch {
		case errors.Is(err, transport.ErrHostAlreadyEnrolled):
			exists++
		case errors.Is(err, transport.ErrEnrollmentRejected):
			rejected++
		default:
			t.Fatalf("unexpected result %v in %v", err, errs)
		}
	}
	if exists != 1 || rejected != racers-1 {
		t.Fatalf("errors = %v, want one ErrHostAlreadyEnrolled and %d ErrEnrollmentRejected (%d repeated after a saturated gate)", errs, racers-1, busy.Load())
	}
	after, _ := store.ListTokens(ctx)
	if len(after) != len(seeded) {
		t.Fatalf("token rows = %d, want %d: a refusal must not write a token", len(after), len(seeded))
	}
	if pending, _ := store.PendingEnrollmentCodes(ctx); pending != 0 {
		t.Fatalf("pending codes = %d, want the code spent", pending)
	}
	t.Logf("%d request(s) repeated after a saturated gate", busy.Load())
}

// A verification that ends without a verdict (a saturated gate, a cancelled or
// expired request) must leave the code as it was: unspent and usable, and
// without any existence answer. The saturated case returns through the same
// AbortsVerification branch as these two, which a test can provoke without
// depending on the speed of the machine.
func TestEnrollHostLeavesTheCodeUnspentWhenTheVerificationEndsWithoutAVerdict(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	ctx := context.Background()
	if err := store.CreateEnrollmentCode(ctx, "generic-aaaaaaaaaaaaaaaaaaa", transport.EnrollmentCode{ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatalf("creating code: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	expired, stop := context.WithDeadline(ctx, time.Now().Add(-time.Second))
	defer stop()
	for name, c := range map[string]context.Context{"cancelled": cancelled, "expired": expired} {
		_, err := store.EnrollHost(c, transport.EnrollmentRequest{
			Code: "generic-aaaaaaaaaaaaaaaaaaa", PresentedHostID: "01JHOST", Token: "t",
			HostExists: func(context.Context, string) (bool, error) { return true, nil },
		})
		if !transport.AbortsVerification(err) || errors.Is(err, transport.ErrHostAlreadyEnrolled) || errors.Is(err, transport.ErrEnrollmentRejected) {
			t.Fatalf("%s: err = %v, want an aborted verification and no answer about the code or the host", name, err)
		}
		if pending, _ := store.PendingEnrollmentCodes(ctx); pending != 1 {
			t.Fatalf("%s: pending codes = %d, want the code still unspent", name, pending)
		}
	}
	if _, err := enrollGeneric(store, "generic-aaaaaaaaaaaaaaaaaaa", "01JNEWHOST"); err != nil {
		t.Fatalf("the code did not survive the aborted attempts: %v", err)
	}
}

// The credential an enrollment mints is hashed through the enrollment gate. If
// the gate fills up after the code was verified, the request must report the
// busy outcome and leave the code unspent: the hash has to happen before the
// code is consumed, or a busy answer would cost the operator a code.
func TestEnrollHostLeavesTheCodeUnspentWhenTheGateIsSaturatedAtTheHashStep(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	ctx := context.Background()
	if err := store.CreateEnrollmentCode(ctx, "plain-code-aaaaaaaaaaaaaaaa", transport.EnrollmentCode{Label: "vps", ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	transport.SaturateEnrollmentGateAfterVerificationForTest(t)

	busy, cancel := context.WithTimeout(transport.WithVerifyWaitBudget(ctx, 20*time.Millisecond), 5*time.Second)
	defer cancel()
	_, err := store.EnrollHost(busy, transport.EnrollmentRequest{Code: "plain-code-aaaaaaaaaaaaaaaa", PresentedHostID: "01JONE", Token: "tok"})
	if !errors.Is(err, transport.ErrVerifierBusy) {
		t.Fatalf("err = %v, want ErrVerifierBusy", err)
	}
	if pending, _ := store.PendingEnrollmentCodes(ctx); pending != 1 {
		t.Fatalf("pending codes = %d, want the code still unspent", pending)
	}
	var tokens int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM ingest_tokens`).Scan(&tokens); err != nil || tokens != 0 {
		t.Fatalf("ingest_tokens rows = %d (err %v), want none", tokens, err)
	}
}

// Enrollment codes are checked through their own gate. These two tests go
// through the store, so they fail if the store verifies codes (or device
// tokens) through the wrong one.
func TestEnrollHostIsNotStarvedByASaturatedGeneralGate(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	ctx := context.Background()
	if err := store.CreateEnrollmentCode(ctx, "plain-code-aaaaaaaaaaaaaaaa", transport.EnrollmentCode{Label: "vps", ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	transport.HoldVerificationGateForTest(t, transport.GeneralGate)
	busy, cancel := context.WithTimeout(transport.WithVerifyWaitBudget(ctx, 50*time.Millisecond), 5*time.Second)
	defer cancel()
	if _, err := store.EnrollHost(busy, transport.EnrollmentRequest{Code: "plain-code-aaaaaaaaaaaaaaaa", PresentedHostID: "01JONE", Token: "tok"}); err != nil {
		t.Fatalf("enrolling while the general gate is saturated: %v", err)
	}
}

func TestDeviceTokenLookupIsNotStarvedBySaturatedEnrollmentGate(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	ctx := context.Background()
	if _, err := store.AddDeviceToken(ctx, "phone", "device-secret"); err != nil {
		t.Fatal(err)
	}
	transport.HoldVerificationGateForTest(t, transport.EnrollmentGate)
	busy := transport.WithVerifyWaitBudget(ctx, 50*time.Millisecond)
	ok, err := store.LookupDeviceToken(busy, "device-secret")
	if err != nil || !ok {
		t.Fatalf("device token lookup while the enrollment gate is saturated: ok=%v err=%v", ok, err)
	}
	// And the saturated gate is the enrollment one: a code check answers busy.
	if err := store.CreateEnrollmentCode(ctx, "plain-code-aaaaaaaaaaaaaaaa", transport.EnrollmentCode{ExpiresAt: time.Now().Add(15 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	_, err = store.EnrollHost(busy, transport.EnrollmentRequest{Code: "plain-code-aaaaaaaaaaaaaaaa", PresentedHostID: "01JONE", Token: "tok"})
	if !errors.Is(err, transport.ErrVerifierBusy) {
		t.Fatalf("enrollment with its gate saturated: err = %v, want ErrVerifierBusy", err)
	}
}
