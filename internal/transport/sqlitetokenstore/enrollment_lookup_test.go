package sqlitetokenstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/transport"
)

// These tests assert on how many Argon2id derivations a request makes, not on
// how long it takes: the property is the work a stranger can make the hub do.
// They use cheap hashing because the count does not depend on the cost, and
// real Argon2id under -race makes them load-sensitive.

const legacyCode = "legacyMigrated_aaaaaaaaaaaa" // 27 characters, old format

func mustNewCode(t *testing.T) string {
	t.Helper()
	code, err := transport.NewEnrollmentCode()
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func legacyCodeN(i int) string {
	return "legacy" + strings.Repeat(string(rune('a'+i)), 21)
}

// seedIdentified stores n pending codes in the new format and returns them.
func seedIdentified(t *testing.T, store *Store, n int, expires time.Time) []string {
	t.Helper()
	var codes []string
	for range n {
		code := mustNewCode(t)
		if err := store.CreateEnrollmentCode(context.Background(), code, transport.EnrollmentCode{Label: "vps", ExpiresAt: expires}); err != nil {
			t.Fatalf("creating code: %v", err)
		}
		codes = append(codes, code)
	}
	return codes
}

func seedLegacy(t *testing.T, store *Store, n int, expires time.Time) []string {
	t.Helper()
	var codes []string
	for i := range n {
		code := legacyCodeN(i)
		if len(code) != 27 {
			t.Fatalf("legacy test code %q has length %d", code, len(code))
		}
		if err := store.CreateEnrollmentCode(context.Background(), code, transport.EnrollmentCode{Label: "old", ExpiresAt: expires}); err != nil {
			t.Fatalf("creating legacy code: %v", err)
		}
		codes = append(codes, code)
	}
	return codes
}

var presentedHosts atomic.Int64

// present redeems code for a host of its own, so one test can redeem several.
func present(store *Store, code string) error {
	host := fmt.Sprintf("01JHOST%d", presentedHosts.Add(1))
	_, err := store.EnrollHost(context.Background(), transport.EnrollmentRequest{Code: code, PresentedHostID: host, Token: "tok"})
	return err
}

func TestAJunkCodeCostsNoDerivationWhateverIsPending(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	seedIdentified(t, store, 12, time.Now().Add(15*time.Minute))
	derivations := transport.CountKeyDerivationsForTest(t)

	for name, code := range map[string]string{
		"unknown id":           mustNewCode(t),
		"legacy-format junk":   "JunkJunkJunkJunkJunkJunkJun",
		"identified, other id": strings.Repeat("a", 16) + "-" + strings.Repeat("b", 32),
		"another unknown id":   mustNewCode(t),
	} {
		if err := present(store, code); !errors.Is(err, transport.ErrEnrollmentRejected) {
			t.Fatalf("%s: err = %v, want ErrEnrollmentRejected", name, err)
		}
	}
	if got := derivations.Load(); got != 0 {
		t.Fatalf("junk codes made %d Argon2id derivations with 12 pending codes, want 0", got)
	}
}

func TestAValidCodeCostsOneVerificationWhateverIsPending(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	codes := seedIdentified(t, store, 12, time.Now().Add(15*time.Minute))
	derivations := transport.CountKeyDerivationsForTest(t)

	// The callback refuses the host after the code was verified, so the only
	// derivation made is the verification itself.
	_, err := store.EnrollHost(context.Background(), transport.EnrollmentRequest{
		Code: codes[7], PresentedHostID: "01JHOST", Token: "tok",
		HostExists: func(context.Context, string) (bool, error) { return true, nil },
	})
	if !errors.Is(err, transport.ErrHostAlreadyEnrolled) {
		t.Fatalf("err = %v, want ErrHostAlreadyEnrolled", err)
	}
	if got := derivations.Load(); got != 1 {
		t.Fatalf("verifying one code among 12 pending made %d derivations, want 1", got)
	}

	// A full redemption adds exactly one more: the hash of the minted token.
	derivations.Store(0)
	if _, err := store.EnrollHost(context.Background(), transport.EnrollmentRequest{Code: codes[3], PresentedHostID: "01JHOST", Token: "tok"}); err != nil {
		t.Fatalf("redeeming: %v", err)
	}
	if got := derivations.Load(); got != 2 {
		t.Fatalf("a redemption made %d derivations, want 2 (verify + hash of the new token)", got)
	}
}

func TestAKnownIDWithAWrongSecretCostsOneVerificationAndKeepsTheCode(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	codes := seedIdentified(t, store, 6, time.Now().Add(15*time.Minute))
	derivations := transport.CountKeyDerivationsForTest(t)

	real := codes[2]
	wrong := real[:17] + mustNewCode(t)[17:]
	if wrong == real {
		t.Fatal("test bug: the guess equals the code")
	}
	if err := present(store, wrong); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("err = %v, want ErrEnrollmentRejected", err)
	}
	if got := derivations.Load(); got != 1 {
		t.Fatalf("a wrong secret for a known id made %d derivations, want 1", got)
	}
	if pending, _ := store.PendingEnrollmentCodes(context.Background()); pending != 6 {
		t.Fatalf("pending = %d, want 6: a wrong guess must not spend the code", pending)
	}
	if err := present(store, real); err != nil {
		t.Fatalf("the real code stopped working after a wrong guess: %v", err)
	}
}

// Unknown id, expired, consumed and wrong secret all give the same answer.
func TestEveryFailureOfAnIdentifiedCodeGivesTheSameError(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	store := newClockedStore(t, &now)
	live := seedIdentified(t, store, 1, now.Add(15*time.Minute))[0]
	stale := seedIdentified(t, store, 1, now.Add(time.Minute))[0]
	spent := seedIdentified(t, store, 1, now.Add(15*time.Minute))[0]
	if err := present(store, spent); err != nil {
		t.Fatalf("spending a code: %v", err)
	}
	now = now.Add(2 * time.Minute)
	derivations := transport.CountKeyDerivationsForTest(t)

	for name, code := range map[string]string{
		"unknown id":   mustNewCode(t),
		"wrong secret": live[:17] + mustNewCode(t)[17:],
		"expired":      stale,
		"consumed":     spent,
	} {
		if err := present(store, code); err != transport.ErrEnrollmentRejected {
			t.Fatalf("%s: err = %v, want exactly ErrEnrollmentRejected", name, err)
		}
	}
	// Only the wrong secret reaches a verification: expired and consumed rows
	// are excluded by the query, like an unknown id.
	if got := derivations.Load(); got != 1 {
		t.Fatalf("derivations = %d, want 1 (the wrong secret only)", got)
	}
}

func TestMalformedCodesAreRefusedWithoutDerivations(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	exp := time.Now().Add(15 * time.Minute)
	good := seedIdentified(t, store, 3, exp)[0]
	seedLegacy(t, store, 3, exp)
	derivations := transport.CountKeyDerivationsForTest(t)

	id := good[:16]
	for name, code := range map[string]string{
		"empty":            "",
		"only the id":      id,
		"id and separator": id + "-",
		"only separator":   "-",
		"oversized":        strings.Repeat("a", transport.MaxEnrollmentCodeLen+1),
		"huge":             strings.Repeat("a", 1<<20),
		"wrong alphabet":   id + "-" + strings.Repeat("!", 32),
		"space":            id + " " + good[17:],
		"uppercase secret": id + "-" + strings.ToUpper(good[17:]),
		"truncated":        good[:len(good)-1],
		"extra suffix":     good + "a",
		"two separators":   id + "--" + good[18:],
	} {
		if err := present(store, code); !errors.Is(err, transport.ErrEnrollmentRejected) {
			t.Fatalf("%s: err = %v, want ErrEnrollmentRejected", name, err)
		}
	}
	if got := derivations.Load(); got != 0 {
		t.Fatalf("malformed codes made %d derivations, want 0", got)
	}
}

func TestLegacyAndIdentifiedCodesStayApart(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	exp := time.Now().Add(15 * time.Minute)
	legacy := seedLegacy(t, store, 3, exp)
	identified := seedIdentified(t, store, 4, exp)
	derivations := transport.CountKeyDerivationsForTest(t)

	// A code in the new format never touches the legacy rows.
	if err := present(store, mustNewCode(t)); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("err = %v", err)
	}
	if got := derivations.Load(); got != 0 {
		t.Fatalf("an unknown identified code made %d derivations with legacy rows present, want 0", got)
	}

	// Legacy-format junk touches only the legacy rows: three, not seven.
	if err := present(store, "JunkJunkJunkJunkJunkJunkJun"); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("err = %v", err)
	}
	if got := derivations.Load(); got != 3 {
		t.Fatalf("legacy-format junk made %d derivations, want 3 (the legacy rows only)", got)
	}

	// The legacy code still enrolls, and the identified ones are unaffected.
	if err := present(store, legacy[1]); err != nil {
		t.Fatalf("a pending legacy code no longer enrolls: %v", err)
	}
	if err := present(store, identified[0]); err != nil {
		t.Fatalf("identified code: %v", err)
	}
	if pending, _ := store.PendingEnrollmentCodes(context.Background()); pending != 5 {
		t.Fatalf("pending = %d, want 5", pending)
	}
}

// A legacy code can never be matched by a code that merely looks identified,
// and an identified row is never matched through the legacy path.
func TestAnIdentifiedRowIsNotReachableThroughTheLegacyPath(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	exp := time.Now().Add(15 * time.Minute)
	identified := seedIdentified(t, store, 1, exp)[0]
	derivations := transport.CountKeyDerivationsForTest(t)

	// Same bytes, but a legacy-length prefix of the real code cannot match.
	if err := present(store, identified[:27]); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("err = %v", err)
	}
	if got := derivations.Load(); got != 0 {
		t.Fatalf("derivations = %d, want 0", got)
	}
}

// The Argon2id hash covers the whole code, id included: editing a row's id in
// the database does not make a different code verify against it.
func TestTheHashBindsTheLookupID(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	code := seedIdentified(t, store, 1, time.Now().Add(15*time.Minute))[0]

	moved := strings.Repeat("c", 16)
	if _, err := store.db.Exec(`UPDATE enrollment_codes SET lookup_id = ?`, moved); err != nil {
		t.Fatalf("moving the id: %v", err)
	}
	forged := moved + code[16:]
	if err := present(store, forged); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("a code rebuilt around a swapped id was accepted: %v", err)
	}
	if err := present(store, code); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("the original code matched a row whose id was moved: %v", err)
	}
}

func TestStoringTwoCodesWithTheSameIDIsRefused(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	ctx := context.Background()
	first := mustNewCode(t)
	second := first[:17] + mustNewCode(t)[17:]
	exp := time.Now().Add(15 * time.Minute)
	if err := store.CreateEnrollmentCode(ctx, first, transport.EnrollmentCode{ExpiresAt: exp}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateEnrollmentCode(ctx, second, transport.EnrollmentCode{ExpiresAt: exp}); !errors.Is(err, transport.ErrEnrollmentCodeIDTaken) {
		t.Fatalf("err = %v, want ErrEnrollmentCodeIDTaken", err)
	}
	if pending, _ := store.PendingEnrollmentCodes(ctx); pending != 1 {
		t.Fatalf("pending = %d, want 1", pending)
	}
}

func TestACodeThatIsNeitherFormatCannotBeStored(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	if err := store.CreateEnrollmentCode(context.Background(), "short", transport.EnrollmentCode{ExpiresAt: time.Now().Add(time.Minute)}); err == nil {
		t.Fatal("storing a code no presented string could ever match should fail")
	}
}

// A tokens.db written by the previous build has enrollment_codes without
// lookup_id and may hold a pending code. Opening it must keep that code usable.
func TestOpeningADatabaseFromThePreviousSchemaKeepsPendingCodesUsable(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	path := filepath.Join(t.TempDir(), "tokens.db")
	hash, err := transport.HashToken(legacyCode)
	if err != nil {
		t.Fatal(err)
	}
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`CREATE TABLE enrollment_codes (
		id               INTEGER PRIMARY KEY AUTOINCREMENT,
		code_hash        TEXT NOT NULL,
		label            TEXT NOT NULL DEFAULT '',
		expected_host_id TEXT NOT NULL DEFAULT '',
		created_at       INTEGER NOT NULL,
		expires_at       INTEGER NOT NULL,
		consumed_at      INTEGER
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(`INSERT INTO enrollment_codes (code_hash, label, created_at, expires_at) VALUES (?, 'old', ?, ?)`,
		hash, time.Now().UnixMilli(), time.Now().Add(10*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	old.Close()

	for range 2 { // opening twice is harmless
		store, err := New(path)
		if err != nil {
			t.Fatalf("opening the previous schema: %v", err)
		}
		defer store.Close()
		if pending, _ := store.PendingEnrollmentCodes(context.Background()); pending != 1 {
			t.Fatalf("pending = %d, want the legacy code kept", pending)
		}
	}
	store, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	derivations := transport.CountKeyDerivationsForTest(t)
	if err := present(store, mustNewCode(t)); !errors.Is(err, transport.ErrEnrollmentRejected) || derivations.Load() != 0 {
		t.Fatalf("new-format code against a migrated legacy row: err = %v, derivations = %d", err, derivations.Load())
	}
	if err := present(store, legacyCode); err != nil {
		t.Fatalf("the pending legacy code did not survive the migration: %v", err)
	}
	// New codes work alongside it.
	fresh := seedIdentified(t, store, 1, time.Now().Add(time.Minute))[0]
	if err := present(store, fresh); err != nil {
		t.Fatalf("a new code on a migrated database: %v", err)
	}
}

// The code expires between the lookup and the consume: the callback runs after
// the code was verified and before it is spent, so advancing the clock there is
// the moment the expiry check of the consume itself decides.
func TestACodeThatExpiresBetweenTheLookupAndTheConsumeIsRefused(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	store := newClockedStore(t, &now)
	code := seedIdentified(t, store, 1, now.Add(time.Minute))[0]

	_, err := store.EnrollHost(context.Background(), transport.EnrollmentRequest{
		Code: code, PresentedHostID: "01JHOST", Token: "tok",
		HostExists: func(context.Context, string) (bool, error) {
			now = now.Add(2 * time.Minute)
			return false, nil
		},
	})
	if !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("err = %v, want ErrEnrollmentRejected", err)
	}
	if tokens, _ := store.ListTokens(context.Background()); len(tokens) != 0 {
		t.Fatalf("tokens = %d, want nothing enrolled", len(tokens))
	}
}

// The tests above that predate the lookup id use legacy-format codes; these
// cover the same behaviours through the identified path.
func TestAnIdentifiedCodeBoundToAHostEnrollsThatHostOnly(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	ctx := context.Background()
	exp := time.Now().Add(15 * time.Minute)
	match, mismatch, absent := mustNewCode(t), mustNewCode(t), mustNewCode(t)
	for _, c := range []string{match, mismatch, absent} {
		if err := store.CreateEnrollmentCode(ctx, c, transport.EnrollmentCode{Label: "bound", ExpectedHostID: "01JBOUND", ExpiresAt: exp}); err != nil {
			t.Fatal(err)
		}
	}

	got, err := store.EnrollHost(ctx, transport.EnrollmentRequest{Code: match, PresentedHostID: "01JBOUND", Token: "tok-1"})
	if err != nil || got.HostID != "01JBOUND" || !got.Bound {
		t.Fatalf("matching host: got %+v, err %v", got, err)
	}
	if _, err := store.EnrollHost(ctx, transport.EnrollmentRequest{Code: mismatch, PresentedHostID: "01JOTHER", Token: "tok-2"}); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("mismatching host err = %v, want ErrEnrollmentRejected", err)
	}
	if _, err := store.EnrollHost(ctx, transport.EnrollmentRequest{Code: mismatch, PresentedHostID: "01JBOUND", Token: "tok-3"}); !errors.Is(err, transport.ErrEnrollmentRejected) {
		t.Fatalf("a code presented for the wrong host must be spent, err = %v", err)
	}
	// No host presented: the pinned one is used.
	got, err = store.EnrollHost(ctx, transport.EnrollmentRequest{Code: absent, Token: "tok-4"})
	if err != nil || got.HostID != "01JBOUND" || !got.Replaced {
		t.Fatalf("no host presented: got %+v, err %v", got, err)
	}
}

func TestAnIdentifiedCodeIsSingleUseUnderConcurrency(t *testing.T) {
	transport.UseCheapHashingForTests(t)
	store, _ := newTestStore(t)
	ctx := context.Background()
	code := seedIdentified(t, store, 1, time.Now().Add(15*time.Minute))[0]

	const racers = 6
	var (
		busy      atomic.Int64
		successes atomic.Int64
		rejected  atomic.Int64
		wg        sync.WaitGroup
	)
	meet := newGather(racers)
	start := make(chan struct{})
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, err := enrollAnswered(ctx, store, transport.EnrollmentRequest{
				Code: code, PresentedHostID: fmt.Sprintf("01JRACE%d", i), Token: "t",
				HostExists: func(_ context.Context, host string) (bool, error) { meet.arrive(t, host); return false, nil },
			}, &busy)
			switch {
			case err == nil:
				successes.Add(1)
			case errors.Is(err, transport.ErrEnrollmentRejected):
				rejected.Add(1)
			default:
				t.Errorf("unexpected error %v", err)
			}
		}()
	}
	close(start)
	wg.Wait()
	if successes.Load() != 1 || rejected.Load() != racers-1 {
		t.Fatalf("successes = %d, rejected = %d, want 1 and %d", successes.Load(), rejected.Load(), racers-1)
	}
}
