package transport

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestTokenVerificationConcurrencyIsBounded is the regression test for
// SEC-06: any number of concurrent requests used to run that many 19 MiB
// Argon2id computations at once.
func TestTokenVerificationConcurrencyIsBounded(t *testing.T) {
	hash, err := HashToken("secret")
	if err != nil {
		t.Fatal(err)
	}
	var running, peak atomic.Int32
	orig := deriveArgon2id
	deriveArgon2id = func(password, salt []byte, time, memory uint32, threads uint8, keyLen uint32) []byte {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		defer running.Add(-1)
		timeSleep(20)
		return orig(password, salt, time, memory, threads, keyLen)
	}
	defer func() { deriveArgon2id = orig }()

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = VerifyAgentTokenContext(context.Background(), "wrong", hash)
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > MaxConcurrentAgentTokenVerifications {
		t.Fatalf("peak concurrent Argon2id computations = %d, want <= %d", got, MaxConcurrentAgentTokenVerifications)
	}
}

func timeSleep(ms int) { time.Sleep(time.Duration(ms) * time.Millisecond) }

func TestTokenVerificationGivesUpWhenSaturated(t *testing.T) {
	hash, err := HashToken("secret")
	if err != nil {
		t.Fatal(err)
	}
	orig := generalVerifier
	generalVerifier = newVerifyGate(1, 50*time.Millisecond)
	defer func() { generalVerifier = orig }()

	if err := generalVerifier.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = VerifyToken("secret", hash)
	if !errors.Is(err, ErrVerifierBusy) {
		t.Fatalf("err = %v, want ErrVerifierBusy", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waited %v for a slot, want a short bounded wait", elapsed)
	}
	generalVerifier.release()
	if ok, err := VerifyToken("secret", hash); err != nil || !ok {
		t.Fatalf("after the slot is free: ok=%v err=%v", ok, err)
	}
}

func TestTokenVerificationHonoursContext(t *testing.T) {
	hash, _ := HashToken("secret")
	orig := generalVerifier
	generalVerifier = newVerifyGate(1, time.Minute)
	defer func() { generalVerifier = orig }()
	_ = generalVerifier.acquire(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if _, err := VerifyTokenContext(ctx, "secret", hash); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context deadline", err)
	}
}

func TestAgentAndGeneralGatesAreIndependent(t *testing.T) {
	hash, _ := HashToken("secret")
	origA, origG := agentVerifier, generalVerifier
	agentVerifier, generalVerifier = newVerifyGate(1, 20*time.Millisecond), newVerifyGate(1, 20*time.Millisecond)
	defer func() { agentVerifier, generalVerifier = origA, origG }()

	_ = agentVerifier.acquire(context.Background())
	if ok, err := VerifyTokenContext(context.Background(), "secret", hash); err != nil || !ok {
		t.Fatalf("saturated agent gate blocked general verification: ok=%v err=%v", ok, err)
	}
	agentVerifier.release()

	_ = generalVerifier.acquire(context.Background())
	if ok, err := VerifyAgentTokenContext(context.Background(), "secret", hash); err != nil || !ok {
		t.Fatalf("saturated general gate blocked agent verification: ok=%v err=%v", ok, err)
	}
	if _, err := VerifyTokenContext(context.Background(), "secret", hash); !errors.Is(err, ErrVerifierBusy) {
		t.Fatalf("general gate err = %v, want ErrVerifierBusy", err)
	}
	generalVerifier.release()
}

// A request scanning many credentials spends its wait budget once, not once
// per credential. The gate's own default wait is deliberately long per slot so
// that only the per-request budget can bring the lookup back in time.
func TestVerificationWaitIsOneBudgetPerRequest(t *testing.T) {
	store := NewMemoryTokenStore()
	for i := range 6 {
		if err := store.AddToken("host-"+string(rune('a'+i)), "token-"+string(rune('a'+i))); err != nil {
			t.Fatal(err)
		}
	}
	orig := agentVerifier
	agentVerifier = newVerifyGate(1, time.Minute)
	origKey := deriveArgon2id
	// Computation is not what is being measured, only the waiting for slots.
	// It holds the slot just long enough for the competitor to queue behind it.
	deriveArgon2id = func(_, _ []byte, _, _ uint32, _ uint8, keyLen uint32) []byte {
		time.Sleep(5 * time.Millisecond)
		return make([]byte, keyLen)
	}
	defer func() { agentVerifier, deriveArgon2id = orig, origKey }()
	// A competitor that keeps the only slot busy in 60ms stints: every single
	// wait is short and succeeds, so only a budget shared by the whole request
	// can stop the scan from taking the sum of them.
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			_ = agentVerifier.acquire(context.Background())
			time.Sleep(60 * time.Millisecond)
			agentVerifier.release()
			time.Sleep(time.Millisecond)
		}
	}()
	defer func() { close(stop); <-done }()
	time.Sleep(10 * time.Millisecond)

	ctx := WithVerifyWaitBudget(context.Background(), 150*time.Millisecond)
	start := time.Now()
	_, _, err := store.Lookup(ctx, "nope")
	elapsed := time.Since(start)
	if !errors.Is(err, ErrVerifierBusy) {
		t.Fatalf("err = %v, want ErrVerifierBusy", err)
	}
	if elapsed > 450*time.Millisecond {
		t.Fatalf("lookup waited %v for one budget of 100ms", elapsed)
	}
}

// Enrollment codes are checked through their own gate: a burst of enrollments
// (or of junk codes) must not make human-facing device-token and action
// confirmation checks answer "busy", and the reverse.
func TestEnrollmentGateIsIndependentOfTheGeneralGate(t *testing.T) {
	hash, _ := HashToken("secret")
	origE, origG := enrollmentVerifier, generalVerifier
	enrollmentVerifier, generalVerifier = newVerifyGate(1, 20*time.Millisecond), newVerifyGate(1, 20*time.Millisecond)
	defer func() { enrollmentVerifier, generalVerifier = origE, origG }()

	_ = enrollmentVerifier.acquire(context.Background())
	if ok, err := VerifyTokenContext(context.Background(), "secret", hash); err != nil || !ok {
		t.Fatalf("a saturated enrollment gate blocked a device/action check: ok=%v err=%v", ok, err)
	}
	if _, err := VerifyEnrollmentCodeContext(context.Background(), "secret", hash); !errors.Is(err, ErrVerifierBusy) {
		t.Fatalf("enrollment gate err = %v, want ErrVerifierBusy", err)
	}
	enrollmentVerifier.release()

	_ = generalVerifier.acquire(context.Background())
	if ok, err := VerifyEnrollmentCodeContext(context.Background(), "secret", hash); err != nil || !ok {
		t.Fatalf("a saturated general gate blocked an enrollment check: ok=%v err=%v", ok, err)
	}
	generalVerifier.release()
}

func TestEnrollmentVerificationConcurrencyIsBounded(t *testing.T) {
	hash, err := HashToken("secret")
	if err != nil {
		t.Fatal(err)
	}
	var running, peak atomic.Int32
	orig := deriveArgon2id
	deriveArgon2id = func(password, salt []byte, time, memory uint32, threads uint8, keyLen uint32) []byte {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		defer running.Add(-1)
		timeSleep(20)
		return orig(password, salt, time, memory, threads, keyLen)
	}
	defer func() { deriveArgon2id = orig }()

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = VerifyEnrollmentCodeContext(context.Background(), "wrong", hash)
		}()
	}
	wg.Wait()
	if got := peak.Load(); got > MaxConcurrentEnrollmentVerifications {
		t.Fatalf("peak concurrent enrollment Argon2id computations = %d, want <= %d", got, MaxConcurrentEnrollmentVerifications)
	}
}

// The three gates together are the process-wide ceiling on Argon2id memory:
// the documented worst case (ADR-0027) is this many 19 MiB computations.
func TestTotalVerificationSlotsAreBounded(t *testing.T) {
	total := MaxConcurrentAgentTokenVerifications + MaxConcurrentOtherTokenVerifications + MaxConcurrentEnrollmentVerifications
	if total != 8 {
		t.Fatalf("total concurrent verifications = %d: update the worst-case memory in token.go and ADR-0027 (%d x 19 MiB)", total, total)
	}
	if argon2Memory != 19*1024 {
		t.Fatalf("argon2Memory = %d KiB, the documented per-verification memory changed", argon2Memory)
	}
}

// Hashing the credential a valid code buys (N parallel requests with one valid
// code each reach it) must stay inside the enrollment gate, or the 152 MiB
// bound on Argon2id memory does not hold.
func TestHashingANewCredentialForEnrollmentIsBoundedByTheEnrollmentGate(t *testing.T) {
	var running, peak atomic.Int32
	orig := deriveArgon2id
	deriveArgon2id = func(password, salt []byte, time, memory uint32, threads uint8, keyLen uint32) []byte {
		n := running.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		defer running.Add(-1)
		timeSleep(20)
		return orig(password, salt, time, memory, threads, keyLen)
	}
	defer func() { deriveArgon2id = orig }()

	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = HashTokenContext(context.Background(), "new-token")
		}()
	}
	wg.Wait()
	if got := peak.Load(); got < 1 || got > MaxConcurrentEnrollmentVerifications {
		t.Fatalf("peak concurrent hashes = %d, want 1..%d", got, MaxConcurrentEnrollmentVerifications)
	}
}

func TestHashingANewCredentialGivesUpWhenTheEnrollmentGateIsSaturated(t *testing.T) {
	orig := enrollmentVerifier
	enrollmentVerifier = newVerifyGate(1, 20*time.Millisecond)
	defer func() { enrollmentVerifier = orig }()
	_ = enrollmentVerifier.acquire(context.Background())
	if _, err := HashTokenContext(context.Background(), "x"); !errors.Is(err, ErrVerifierBusy) {
		t.Fatalf("err = %v, want ErrVerifierBusy", err)
	}
	enrollmentVerifier.release()
}
