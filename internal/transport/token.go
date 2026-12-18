// Package transport implements Bitácora's agent-to-hub wire protocol
// (ADR-0008): the POST /v1/ingest endpoint over HTTP/2 with a Protobuf
// body, Argon2id-hashed per-agent tokens bound to a host_id, and batch
// idempotency by ULID.
package transport

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"
)

// Argon2id parameters. These match the RFC 9106 "second recommended"
// interactive profile — the hub verifies a token on every request, so it
// can't afford the higher memory profile meant for offline password
// storage without a real latency cost per ingest call.
const (
	argon2Time    = 2
	argon2Memory  = 19 * 1024 // KiB
	argon2Threads = 1
	argon2KeyLen  = 32
	saltLen       = 16
)

// Argon2id verification is bounded by three independent process-wide gates, so
// no class of traffic can starve another. Every verification allocates
// argon2Memory (19 MiB: m=19456 KiB, t=2, p=1) and burns a core for tens of
// milliseconds.
//
//   - agent gate: 4 slots for ingest tokens (ingest, manifest, package-claim),
//     the busiest and most exposed path: 4 x 19 MiB = 76 MiB, at most 4 cores,
//     about 100 credential checks per second, far above what a small fleet
//     needs (one request per 15 s per agent).
//   - general gate: 2 slots for the human-facing checks (device tokens, action
//     confirmation): 2 x 19 MiB = 38 MiB, at most 2 cores. These are
//     interactive and low-volume, so two are plenty.
//   - enrollment gate: 2 slots for enrollment codes. POST /v1/enroll is
//     reachable without a credential, so a burst of enrollments (or of junk
//     codes) saturates this gate and nothing else: people using the panel
//     never see "busy" because servers are being installed, and the reverse.
//     2 x 19 MiB = 38 MiB, at most 2 cores.
//
// Worst case Argon2 memory through the gates is therefore 8 x 19 MiB = 152 MiB
// regardless of client count. Hashing the credential an enrollment mints goes
// through the enrollment gate (HashTokenContext). Creating a code (HashToken)
// is not gated: it needs an authenticated operator.
const (
	MaxConcurrentAgentTokenVerifications = 4
	MaxConcurrentOtherTokenVerifications = 2
	MaxConcurrentEnrollmentVerifications = 2
)

// MaxTokenVerificationWait is the default time one verification waits for a
// free slot, and the per-request budget callers attach with
// WithVerifyWaitBudget: a request that scans many credentials spends it once,
// not once per credential. Waiting briefly absorbs bursts (many agents
// flushing together); giving up keeps requests from queueing without bound
// while an attack saturates the slots. Callers answer 503 and the agent
// retries with backoff.
const MaxTokenVerificationWait = 2 * time.Second

// ErrVerifierBusy means no Argon2id slot became free in time. It says nothing
// about the token.
var ErrVerifierBusy = errors.New("token verification is saturated")

// AbortsVerification reports whether err from a verification means the check
// could not be made (saturated or cancelled), as opposed to a stored hash that
// is merely unusable. Loops over candidate hashes skip the latter and must stop
// on the former.
func AbortsVerification(err error) bool {
	return errors.Is(err, ErrVerifierBusy) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

type waitBudgetKey struct{}

type waitBudget struct {
	mu        sync.Mutex
	remaining time.Duration
	completed int
}

// VerificationsCompleted reports how many Argon2id comparisons finished for
// requests carrying ctx (as made by WithVerifyWaitBudget). A failed-auth budget
// may be refunded only when this is zero or the token verified: once any
// comparison has run, the client has already consumed verification work, and
// cancelling or hitting saturation afterwards must not buy it back.
func VerificationsCompleted(ctx context.Context) int {
	budget, _ := ctx.Value(waitBudgetKey{}).(*waitBudget)
	if budget == nil {
		return 0
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	return budget.completed
}

// WithVerifyWaitBudget returns a context whose verifications may wait for gate
// slots for at most d in total.
func WithVerifyWaitBudget(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, waitBudgetKey{}, &waitBudget{remaining: d})
}

// verifyGate is a counting semaphore with a bounded wait.
type verifyGate struct {
	slots chan struct{}
	wait  time.Duration
}

func newVerifyGate(n int, wait time.Duration) *verifyGate {
	return &verifyGate{slots: make(chan struct{}, n), wait: wait}
}

func (g *verifyGate) acquire(ctx context.Context) error {
	select {
	case g.slots <- struct{}{}:
		return nil
	default:
	}
	wait := g.wait
	budget, _ := ctx.Value(waitBudgetKey{}).(*waitBudget)
	if budget != nil {
		budget.mu.Lock()
		wait = budget.remaining
		budget.mu.Unlock()
	}
	if wait <= 0 {
		return ErrVerifierBusy
	}
	start := time.Now()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	defer func() {
		if budget != nil {
			budget.mu.Lock()
			budget.remaining -= time.Since(start)
			budget.mu.Unlock()
		}
	}()
	select {
	case g.slots <- struct{}{}:
		return nil
	case <-timer.C:
		return ErrVerifierBusy
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (g *verifyGate) release() { <-g.slots }

var (
	agentVerifier   = newVerifyGate(MaxConcurrentAgentTokenVerifications, MaxTokenVerificationWait)
	generalVerifier = newVerifyGate(MaxConcurrentOtherTokenVerifications, MaxTokenVerificationWait)
	// enrollmentVerifier is separate so that unauthenticated enrollment
	// traffic cannot make a person's device or action check answer 503.
	enrollmentVerifier = newVerifyGate(MaxConcurrentEnrollmentVerifications, MaxTokenVerificationWait)
)

// deriveArgon2id is argon2.IDKey, replaceable by tests that observe concurrency.
var deriveArgon2id = argon2.IDKey

// hashCost is what HashToken uses; tests lower it through
// UseCheapHashingForTests.
var hashCost = argon2Params{time: argon2Time, memory: argon2Memory, threads: argon2Threads}

// UseCheapHashingForTests makes tokens hashed from now on cheap to verify, so
// tests that authenticate dozens of times stay fast under -race. Verification
// reads its cost from the stored hash, so only hashes created while it is
// active are affected. It panics outside a test binary, so a production hub can
// never run with weakened parameters, and restores the real cost on cleanup.
func UseCheapHashingForTests(t testing.TB) {
	if !testing.Testing() {
		panic("transport: UseCheapHashingForTests called outside a test binary")
	}
	t.Helper()
	prev := hashCost
	hashCost = argon2Params{time: 1, memory: 64, threads: 1}
	t.Cleanup(func() { hashCost = prev })
}

// VerificationGate names a verification gate for HoldVerificationGateForTest.
type VerificationGate int

const (
	// GeneralGate is the gate of device tokens and action confirmation.
	GeneralGate VerificationGate = iota
	// EnrollmentGate is the gate of enrollment codes.
	EnrollmentGate
)

// HoldVerificationGateForTest takes every slot of one gate until the test
// ends, so a test in another package can show which checks that gate does and
// does not affect. It panics outside a test binary.
func HoldVerificationGateForTest(t testing.TB, which VerificationGate) {
	if !testing.Testing() {
		panic("transport: HoldVerificationGateForTest called outside a test binary")
	}
	t.Helper()
	gate := generalVerifier
	if which == EnrollmentGate {
		gate = enrollmentVerifier
	}
	for range cap(gate.slots) {
		if err := gate.acquire(context.Background()); err != nil {
			t.Fatalf("holding the verification gate: %v", err)
		}
	}
	t.Cleanup(func() {
		for range cap(gate.slots) {
			gate.release()
		}
	})
}

// afterEnrollmentVerification, when set by a test, runs right after an
// enrollment code verification released its gate slot. It is nil in production.
var afterEnrollmentVerification func()

// SaturateEnrollmentGateAfterVerificationForTest makes the enrollment gate full
// from the moment the first enrollment code verification has finished, so the
// next thing that needs a slot (hashing the credential a redemption mints) finds
// none. It lets a test show what a request does when the gate saturates between
// the two steps. It panics outside a test binary.
func SaturateEnrollmentGateAfterVerificationForTest(t testing.TB) {
	if !testing.Testing() {
		panic("transport: SaturateEnrollmentGateAfterVerificationForTest called outside a test binary")
	}
	t.Helper()
	var once sync.Once
	afterEnrollmentVerification = func() {
		once.Do(func() {
			for range cap(enrollmentVerifier.slots) {
				if err := enrollmentVerifier.acquire(context.Background()); err != nil {
					t.Errorf("saturating the enrollment gate: %v", err)
					return
				}
			}
		})
	}
	t.Cleanup(func() {
		afterEnrollmentVerification = nil
		// Release only what the hook took: none when it never fired.
		for len(enrollmentVerifier.slots) > 0 {
			enrollmentVerifier.release()
		}
	})
}

// CountKeyDerivationsForTest counts every Argon2id derivation made from now on
// (verifications and hashes alike) until the test ends. Tests assert on the
// count, not on time, because the property under test is how much work a
// request makes the hub do. It panics outside a test binary.
func CountKeyDerivationsForTest(t testing.TB) *atomic.Int64 {
	if !testing.Testing() {
		panic("transport: CountKeyDerivationsForTest called outside a test binary")
	}
	t.Helper()
	var n atomic.Int64
	orig := deriveArgon2id
	deriveArgon2id = func(password, salt []byte, time, memory uint32, threads uint8, keyLen uint32) []byte {
		n.Add(1)
		return orig(password, salt, time, memory, threads, keyLen)
	}
	t.Cleanup(func() { deriveArgon2id = orig })
	return &n
}

// HashToken returns an encoded Argon2id hash of token, in the standard
// $argon2id$v=...$m=...,t=...,p=...$salt$hash form — the same shape
// libraries like passlib and PHP's password_hash produce, so it's
// recognizable and future-portable.
func HashToken(token string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("generating salt: %w", err)
	}
	hash := deriveArgon2id([]byte(token), salt, hashCost.time, hashCost.memory, hashCost.threads, argon2KeyLen)

	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, hashCost.memory, hashCost.time, hashCost.threads,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

// HashTokenContext is HashToken through the enrollment gate. Redeeming a valid
// enrollment code hashes the new ingest token; N parallel requests with the
// same valid code each reach that point, so the hash must be bounded like the
// verification that preceded it. It returns ErrVerifierBusy (or the context's
// error) when no slot frees up in time; callers must treat that as "nothing
// happened", which is why it runs before the code is consumed.
func HashTokenContext(ctx context.Context, token string) (string, error) {
	if err := enrollmentVerifier.acquire(ctx); err != nil {
		return "", err
	}
	defer enrollmentVerifier.release()
	return HashToken(token)
}

// VerifyToken reports whether token matches encodedHash, in constant time
// with respect to the hash comparison (the Argon2id computation itself is
// not secret-independent-time, but that's true of any KDF-based check).
func VerifyToken(token, encodedHash string) (bool, error) {
	return VerifyTokenContext(context.Background(), token, encodedHash)
}

// VerifyAgentTokenContext verifies an agent ingest token through the agent
// gate. Enrollment codes use VerifyEnrollmentCodeContext; everything else that is not an
// agent ingest token uses VerifyTokenContext.
func VerifyAgentTokenContext(ctx context.Context, token, encodedHash string) (bool, error) {
	return verifyThrough(ctx, agentVerifier, token, encodedHash)
}

// VerifyEnrollmentCodeContext verifies a one-time enrollment code through the
// enrollment gate, with the same contract as VerifyTokenContext.
func VerifyEnrollmentCodeContext(ctx context.Context, code, encodedHash string) (bool, error) {
	ok, err := verifyThrough(ctx, enrollmentVerifier, code, encodedHash)
	if hook := afterEnrollmentVerification; hook != nil {
		hook()
	}
	return ok, err
}

// VerifyTokenContext is VerifyToken that first takes one of the general
// Argon2id slots (MaxConcurrentOtherTokenVerifications). It returns
// ErrVerifierBusy when none frees up in time and the context's error if ctx
// ends first; callers looping over several hashes must stop on either rather
// than treat them as "no match".
func VerifyTokenContext(ctx context.Context, token, encodedHash string) (bool, error) {
	return verifyThrough(ctx, generalVerifier, token, encodedHash)
}

func verifyThrough(ctx context.Context, gate *verifyGate, token, encodedHash string) (bool, error) {
	params, salt, wantHash, err := decodeHash(encodedHash)
	if err != nil {
		return false, err
	}
	if err := gate.acquire(ctx); err != nil {
		return false, err
	}
	defer gate.release()

	gotHash := deriveArgon2id([]byte(token), salt, params.time, params.memory, params.threads, uint32(len(wantHash)))
	if budget, _ := ctx.Value(waitBudgetKey{}).(*waitBudget); budget != nil {
		budget.mu.Lock()
		budget.completed++
		budget.mu.Unlock()
	}
	return subtle.ConstantTimeCompare(gotHash, wantHash) == 1, nil
}

type argon2Params struct {
	memory  uint32
	time    uint32
	threads uint8
}

func decodeHash(encoded string) (params argon2Params, salt, hash []byte, err error) {
	parts := strings.Split(encoded, "$")
	// parts[0] is "" (leading $), [1]="argon2id", [2]="v=..", [3]="m=..,t=..,p=..", [4]=salt, [5]=hash
	if len(parts) != 6 || parts[1] != "argon2id" {
		return params, nil, nil, fmt.Errorf("unrecognized hash format")
	}

	var version int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &version); err != nil {
		return params, nil, nil, fmt.Errorf("parsing version: %w", err)
	}
	if version != argon2.Version {
		return params, nil, nil, fmt.Errorf("unsupported argon2 version %d", version)
	}

	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &params.memory, &params.time, &params.threads); err != nil {
		return params, nil, nil, fmt.Errorf("parsing params: %w", err)
	}

	salt, err = base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return params, nil, nil, fmt.Errorf("decoding salt: %w", err)
	}
	hash, err = base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return params, nil, nil, fmt.Errorf("decoding hash: %w", err)
	}

	return params, salt, hash, nil
}
