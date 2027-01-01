package hubauth

// TOTP replay protection (ADR-0035 §13, amendment to ADR-0023 :49-51): a code
// is accepted only when its time step is later than the last accepted one,
// the remembered step is persisted with the credential, and a reused code is
// indistinguishable from a wrong one.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"
)

var replayEpoch = time.Unix(1_700_000_000, 0).UTC()

func stepOf(at time.Time) uint64 {
	return uint64(at.Unix() / int64(totpPeriod.Seconds()))
}

func readStateForTest(t *testing.T, store *LocalStore) localAuthState {
	t.Helper()
	store.mu.Lock()
	defer store.mu.Unlock()
	state, err := store.readState()
	if err != nil {
		t.Fatalf("readState: %v", err)
	}
	return state
}

// wrongCode returns a well-formed code that is valid for none of the three
// steps the window accepts at "at".
func wrongCode(key []byte, at time.Time) string {
	valid := map[string]bool{}
	for _, offset := range []time.Duration{-totpPeriod, 0, totpPeriod} {
		valid[totpCode(key, at.Add(offset))] = true
	}
	for _, candidate := range []string{"000000", "111111", "222222", "333333"} {
		if !valid[candidate] {
			return candidate
		}
	}
	panic("no wrong code found")
}

func TestTOTPCodeIsAcceptedOnlyOnce(t *testing.T) {
	store, key := initializedLocalStore(t, replayEpoch)
	code := totpCode(key, replayEpoch)
	if _, err := store.Authenticate("password", code); err != nil {
		t.Fatalf("first use: %v", err)
	}
	if got := readStateForTest(t, store).LastTOTPStep; got != stepOf(replayEpoch) {
		t.Fatalf("remembered step = %d, want %d", got, stepOf(replayEpoch))
	}
	if _, err := store.Authenticate("password", code); !errors.Is(err, ErrInvalidLocalCredentials) {
		t.Fatalf("second use: got %v, want invalid credentials", err)
	}
	if failures := readStateForTest(t, store).Failures; failures != 1 {
		t.Fatalf("a replay counted %d failures, want 1 like a wrong code", failures)
	}
}

func TestTOTPCodeOfAnEarlierStepIsRejectedAfterANewerOne(t *testing.T) {
	store, key := initializedLocalStore(t, replayEpoch)
	// The ±1 window accepts the next step's code now.
	if _, err := store.Authenticate("password", totpCode(key, replayEpoch.Add(totpPeriod))); err != nil {
		t.Fatalf("next-step code: %v", err)
	}
	if _, err := store.Authenticate("password", totpCode(key, replayEpoch)); !errors.Is(err, ErrInvalidLocalCredentials) {
		t.Fatalf("earlier-step code after a newer one: got %v, want invalid credentials", err)
	}
	if _, err := store.Authenticate("password", totpCode(key, replayEpoch.Add(-totpPeriod))); !errors.Is(err, ErrInvalidLocalCredentials) {
		t.Fatalf("previous-step code after a newer one: got %v, want invalid credentials", err)
	}
	later := replayEpoch.Add(2 * totpPeriod)
	store.now = func() time.Time { return later }
	if _, err := store.Authenticate("password", totpCode(key, later)); err != nil {
		t.Fatalf("a later step must still be accepted: %v", err)
	}
}

func TestTOTPReplayRejectedAfterRestart(t *testing.T) {
	store, key := initializedLocalStore(t, replayEpoch)
	code := totpCode(key, replayEpoch)
	if _, err := store.Authenticate("password", code); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenLocalStore(store.path, store.keyPath)
	if err != nil {
		t.Fatal(err)
	}
	reopened.now = func() time.Time { return replayEpoch }
	if _, err := reopened.Authenticate("password", code); !errors.Is(err, ErrInvalidLocalCredentials) {
		t.Fatalf("replayed TOTP after a restart: got %v, want invalid credentials", err)
	}
}

func TestConcurrentSubmissionsOfOneTOTPCodeSucceedExactlyOnce(t *testing.T) {
	store, key := initializedLocalStore(t, replayEpoch)
	code := totpCode(key, replayEpoch)
	const attempts = 8
	var wg sync.WaitGroup
	results := make(chan error, attempts)
	for range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := store.AuthenticateFromIP("password", code, "192.0.2.30")
			results <- err
		}()
	}
	wg.Wait()
	close(results)
	successes := 0
	for err := range results {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrInvalidLocalCredentials), errors.Is(err, ErrLocalAuthLocked):
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	if successes != 1 {
		t.Fatalf("%d concurrent submissions of one code succeeded, want exactly 1", successes)
	}
}

func TestACredentialFileWithoutTheRememberedStepLoadsAndIsProtected(t *testing.T) {
	store, key := initializedLocalStore(t, replayEpoch)
	// An older binary writes no last_totp_step (and drops it on its next
	// write after a downgrade).
	raw, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "last_totp_step")
	raw, err = json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if err := writePrivateFile(store.path, raw); err != nil {
		t.Fatal(err)
	}
	reopened, err := OpenLocalStore(store.path, store.keyPath)
	if err != nil {
		t.Fatalf("an older credential file no longer loads: %v", err)
	}
	reopened.now = func() time.Time { return replayEpoch }
	code := totpCode(key, replayEpoch)
	if _, err := reopened.Authenticate("password", code); err != nil {
		t.Fatalf("login on an older credential file: %v", err)
	}
	if _, err := reopened.Authenticate("password", code); !errors.Is(err, ErrInvalidLocalCredentials) {
		t.Fatalf("replay on an older credential file: got %v, want invalid credentials", err)
	}
}

func TestAMalformedRememberedStepMakesTheStateUnreadable(t *testing.T) {
	store, _ := initializedLocalStore(t, replayEpoch)
	raw, err := os.ReadFile(store.path)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["last_totp_step"] = "not-a-step"
	raw, _ = json.Marshal(fields)
	if err := writePrivateFile(store.path, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLocalStore(store.path, store.keyPath); err == nil {
		t.Fatal("a malformed last_totp_step was accepted instead of failing closed")
	}
}

func TestReplayedCodeGetsTheSameHTTPAnswerAsAWrongCode(t *testing.T) {
	store, key := initializedLocalStore(t, replayEpoch)
	auth, err := NewWithLocal(context.Background(), Config{InsecureCookies: true}, store)
	if err != nil {
		t.Fatal(err)
	}
	auth.now = func() time.Time { return replayEpoch }
	code := totpCode(key, replayEpoch)
	if rec := postLocalLogin(auth, code); rec.Code != http.StatusOK {
		t.Fatalf("first login = %d %s", rec.Code, rec.Body.String())
	}
	replayed := postLocalLogin(auth, code)
	wrong := postLocalLogin(auth, wrongCode(key, replayEpoch))
	if replayed.Code != wrong.Code || replayed.Body.String() != wrong.Body.String() {
		t.Fatalf("replay answered %d %q, a wrong code %d %q", replayed.Code, replayed.Body.String(), wrong.Code, wrong.Body.String())
	}
	if replayed.Code != http.StatusUnauthorized {
		t.Fatalf("replay status = %d, want 401", replayed.Code)
	}
	if len(replayed.Result().Cookies()) != 0 {
		t.Fatal("a replayed code received a session cookie")
	}
	// Replays count toward the lockout exactly like wrong codes: two
	// failures so far, three more reach the five-attempt lockout.
	for range localAuthMaxFailures - 2 {
		postLocalLogin(auth, code)
	}
	if locked := readStateForTest(t, store).LockedUntil; !locked.Equal(replayEpoch.Add(localAuthLockout)) {
		t.Fatalf("locked until %s after five failures including replays, want %s", locked, replayEpoch.Add(localAuthLockout))
	}
}

func TestRecoveryCodesDoNotMoveTheRememberedStep(t *testing.T) {
	store := newLocalStoreForTest(t)
	secret, recovery, err := store.Initialize("password")
	if err != nil {
		t.Fatal(err)
	}
	store.now = func() time.Time { return replayEpoch }
	key, err := totpEncoding.DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Authenticate("password", recovery[0]); err != nil {
		t.Fatalf("recovery code: %v", err)
	}
	if got := readStateForTest(t, store).LastTOTPStep; got != 0 {
		t.Fatalf("a recovery code moved the remembered step to %d", got)
	}
	if _, err := store.Authenticate("password", recovery[0]); !errors.Is(err, ErrInvalidLocalCredentials) {
		t.Fatalf("a recovery code was accepted twice: %v", err)
	}
	if _, err := store.Authenticate("password", totpCode(key, replayEpoch)); err != nil {
		t.Fatalf("TOTP after a recovery code: %v", err)
	}
}

func TestRotateTOTPResetsTheRememberedStep(t *testing.T) {
	store, key := initializedLocalStore(t, replayEpoch)
	if _, err := store.Authenticate("password", totpCode(key, replayEpoch.Add(totpPeriod))); err != nil {
		t.Fatal(err)
	}
	secret, _, err := store.RotateTOTP()
	if err != nil {
		t.Fatal(err)
	}
	if got := readStateForTest(t, store).LastTOTPStep; got != 0 {
		t.Fatalf("rotate-totp kept remembered step %d for the replaced secret", got)
	}
	newKey, err := totpEncoding.DecodeString(secret)
	if err != nil {
		t.Fatal(err)
	}
	// The new secret's code for the current step is not a replay of
	// anything, even though the old secret already used a later step.
	if _, err := store.Authenticate("password", totpCode(newKey, replayEpoch)); err != nil {
		t.Fatalf("first code of the rotated secret: %v", err)
	}
}

func TestPasswordAndRecoveryRotationsKeepTheRememberedStep(t *testing.T) {
	store, key := initializedLocalStore(t, replayEpoch)
	code := totpCode(key, replayEpoch)
	if _, err := store.Authenticate("password", code); err != nil {
		t.Fatal(err)
	}
	if err := store.RotatePassword("rotated-password"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RegenerateRecoveryCodes(); err != nil {
		t.Fatal(err)
	}
	if got := readStateForTest(t, store).LastTOTPStep; got != stepOf(replayEpoch) {
		t.Fatalf("remembered step = %d after rotations that keep the TOTP secret, want %d", got, stepOf(replayEpoch))
	}
	if _, err := store.Authenticate("rotated-password", code); !errors.Is(err, ErrInvalidLocalCredentials) {
		t.Fatalf("a used code was accepted again after a password rotation: %v", err)
	}
}

func TestInitStartsWithNoRememberedStep(t *testing.T) {
	store, _ := initializedLocalStore(t, replayEpoch)
	if got := readStateForTest(t, store).LastTOTPStep; got != 0 {
		t.Fatalf("init remembered step %d, want 0", got)
	}
}

func TestSetupConfirmationCodeCannotBeReplayedToSignIn(t *testing.T) {
	now := replayEpoch
	store := newLocalStoreForTest(t)
	store.now = func() time.Time { return now }
	auth, err := NewBoundary(context.Background(), Config{InsecureCookies: true}, store)
	if err != nil {
		t.Fatal(err)
	}
	auth.now = func() time.Time { return now }
	token, _, err := store.IssueSetupToken(SetupInstall, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, secret := runWebSetup(t, auth, token, now)
	if got := readStateForTest(t, store).LastTOTPStep; got != stepOf(now) {
		t.Fatalf("remembered step after setup = %d, want the confirmation's step %d", got, stepOf(now))
	}
	if _, err := store.AuthenticateUserFromIP("setup-user-name", setupTestPassword, totpCode(secret, now), ""); !errors.Is(err, ErrInvalidLocalCredentials) {
		t.Fatalf("the setup confirmation code signed in again: %v", err)
	}
	if _, err := store.AuthenticateUserFromIP("setup-user-name", setupTestPassword, totpCode(secret, now.Add(totpPeriod)), ""); err != nil {
		t.Fatalf("the next step after setup: %v", err)
	}
}

func TestRecoverResetsTheRememberedStepToTheNewEnrolment(t *testing.T) {
	store, key := initializedLocalStore(t, replayEpoch)
	// The replaced credential remembered a step later than the recovery's.
	if _, err := store.Authenticate("password", totpCode(key, replayEpoch.Add(totpPeriod))); err != nil {
		t.Fatal(err)
	}
	auth, err := NewBoundary(context.Background(), Config{InsecureCookies: true}, store)
	if err != nil {
		t.Fatal(err)
	}
	auth.now = func() time.Time { return replayEpoch }
	token, _, err := store.IssueSetupToken(SetupRecovery, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, secret := runWebSetup(t, auth, token, replayEpoch)
	if got := readStateForTest(t, store).LastTOTPStep; got != stepOf(replayEpoch) {
		t.Fatalf("remembered step after recover = %d, want the new enrolment's step %d", got, stepOf(replayEpoch))
	}
	if _, err := store.AuthenticateUserFromIP("setup-user-name", setupTestPassword, totpCode(secret, replayEpoch.Add(totpPeriod)), ""); err != nil {
		t.Fatalf("the new secret's next step after recover: %v", err)
	}
}
