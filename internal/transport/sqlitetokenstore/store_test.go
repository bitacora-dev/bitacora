package sqlitetokenstore

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/bitacora-dev/bitacora/internal/transport"
)

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()

	path := filepath.Join(t.TempDir(), "tokens.db")
	store, err := New(path)
	if err != nil {
		t.Fatalf("opening token store: %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Fatalf("closing token store: %v", err)
		}
	})
	return store, path
}

func TestStore_LookupReturnsBoundHostID(t *testing.T) {
	store, _ := newTestStore(t)

	if err := store.AddToken("host-a", "token-a"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	hostID, ok, err := store.Lookup(context.Background(), "token-a")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok || hostID != "host-a" {
		t.Fatalf("expected host-a, got hostID=%q ok=%v", hostID, ok)
	}
}

func TestStore_LookupRejectsUnknownToken(t *testing.T) {
	store, _ := newTestStore(t)

	if err := store.AddToken("host-a", "token-a"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	_, ok, err := store.Lookup(context.Background(), "no-such-token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Fatal("expected an unknown token not to resolve")
	}
}

func TestStore_LookupDoesNotConfuseHosts(t *testing.T) {
	store, _ := newTestStore(t)

	if err := store.AddToken("host-a", "token-a"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := store.AddToken("host-b", "token-b"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	hostID, ok, err := store.Lookup(context.Background(), "token-b")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok || hostID != "host-b" {
		t.Fatalf("expected host-b, got hostID=%q ok=%v", hostID, ok)
	}
}

func TestStore_PersistsTokensAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.db")

	store, err := New(path)
	if err != nil {
		t.Fatalf("opening token store: %v", err)
	}
	if err := store.AddToken("host-a", "token-a"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing token store: %v", err)
	}

	reopened, err := New(path)
	if err != nil {
		t.Fatalf("reopening token store: %v", err)
	}
	defer reopened.Close()

	hostID, ok, err := reopened.Lookup(context.Background(), "token-a")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !ok || hostID != "host-a" {
		t.Fatalf("expected persisted token for host-a, got hostID=%q ok=%v", hostID, ok)
	}
}

func TestStore_DoesNotStorePlaintextToken(t *testing.T) {
	store, path := newTestStore(t)

	if err := store.AddToken("host-a", "token-a"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("opening raw db: %v", err)
	}
	defer db.Close()

	var stored string
	if err := db.QueryRow(`SELECT token_hash FROM ingest_tokens WHERE host_id = ?`, "host-a").Scan(&stored); err != nil {
		t.Fatalf("reading stored hash: %v", err)
	}
	if stored == "token-a" {
		t.Fatal("expected token hash, got plaintext token")
	}
}

func TestStore_DeviceTokensPersistSeparatelyFromIngestTokens(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.db")

	store, err := New(path)
	if err != nil {
		t.Fatalf("opening token store: %v", err)
	}
	if _, err := store.AddDeviceToken(context.Background(), "phone", "device-token"); err != nil {
		t.Fatalf("adding device token: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("closing token store: %v", err)
	}

	reopened, err := New(path)
	if err != nil {
		t.Fatalf("reopening token store: %v", err)
	}
	defer reopened.Close()

	listed, err := reopened.ListDeviceTokens(context.Background())
	if err != nil {
		t.Fatalf("listing device tokens: %v", err)
	}
	if len(listed) != 1 || listed[0].Label != "phone" {
		t.Fatalf("expected the persisted device token, got %+v", listed)
	}
	valid, err := reopened.LookupDeviceToken(context.Background(), "device-token")
	if err != nil {
		t.Fatalf("looking up device token: %v", err)
	}
	if !valid {
		t.Fatal("expected persisted device token to validate")
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("opening raw db: %v", err)
	}
	defer db.Close()
	var stored string
	if err := db.QueryRow(`SELECT token_hash FROM device_tokens LIMIT 1`).Scan(&stored); err != nil {
		t.Fatalf("reading device token hash: %v", err)
	}
	if stored == "device-token" {
		t.Fatal("expected device token hash, got plaintext token")
	}
}

func TestStore_AddTokenRejectsInvalidHostID(t *testing.T) {
	store, _ := newTestStore(t)
	for _, id := range []string{"", "../evil", "a/b", ".."} {
		if err := store.AddToken(id, "secret-token"); err == nil {
			t.Errorf("AddToken(%q): expected an error", id)
		}
	}
}

func TestStore_RevokedDeviceTokenStopsValidatingAndStaysOnDisk(t *testing.T) {
	store, path := newTestStore(t)
	ctx := context.Background()
	id, err := store.AddDeviceToken(ctx, "laptop", "token-one")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.AddDeviceToken(ctx, "phone", "token-two"); err != nil {
		t.Fatal(err)
	}

	revoked, err := store.RevokeDeviceToken(ctx, id)
	if err != nil || !revoked {
		t.Fatalf("RevokeDeviceToken = %v, %v; want true", revoked, err)
	}
	if again, _ := store.RevokeDeviceToken(ctx, id); again {
		t.Fatal("a second revocation reported success")
	}
	if valid, _ := store.LookupDeviceToken(ctx, "token-one"); valid {
		t.Fatal("a revoked device token still validates")
	}
	if valid, _ := store.LookupDeviceToken(ctx, "token-two"); !valid {
		t.Fatal("revoking one device broke another")
	}
	listed, _ := store.ListDeviceTokens(ctx)
	if len(listed) != 1 || listed[0].Label != "phone" {
		t.Fatalf("list after revoke = %+v, want only the phone", listed)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var revokedAt sql.NullInt64
	if err := db.QueryRow(`SELECT revoked_at FROM device_tokens WHERE id = ?`, id).Scan(&revokedAt); err != nil || !revokedAt.Valid {
		t.Fatalf("revoked row must stay with its revocation time: %v %v", revokedAt, err)
	}
}

func TestStore_DeviceTokenRecordsLastUse(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	if _, err := store.AddDeviceToken(ctx, "laptop", "token-one"); err != nil {
		t.Fatal(err)
	}
	if listed, _ := store.ListDeviceTokens(ctx); listed[0].LastUsedAt != nil {
		t.Fatal("a device that never read shows a last use")
	}
	if valid, _ := store.LookupDeviceToken(ctx, "token-one"); !valid {
		t.Fatal("token should validate")
	}
	if listed, _ := store.ListDeviceTokens(ctx); listed[0].LastUsedAt == nil {
		t.Fatal("a device that read shows no last use")
	}
}

// A database written before device-token revocation existed must open, keep
// its devices working and gain the new columns.
func TestStore_MigratesAnOldDeviceTokensTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tokens.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := transport.HashToken("old-device")
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE device_tokens (id INTEGER PRIMARY KEY AUTOINCREMENT, token_hash TEXT NOT NULL, created_at INTEGER NOT NULL)`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.Exec(`INSERT INTO device_tokens (token_hash, created_at) VALUES (?, 1)`, hash); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	store, err := New(path)
	if err != nil {
		t.Fatalf("opening an old database: %v", err)
	}
	defer store.Close()
	if valid, err := store.LookupDeviceToken(context.Background(), "old-device"); err != nil || !valid {
		t.Fatalf("a pre-existing device token must keep working: %v %v", valid, err)
	}
	listed, err := store.ListDeviceTokens(context.Background())
	if err != nil || len(listed) != 1 || listed[0].Label != "" {
		t.Fatalf("list = %+v, %v; want the old device with no label", listed, err)
	}
}

// The revocation re-check after a hash match must fail closed: a database
// error or a cancelled caller must never turn into "authenticated".
func TestStore_DeviceRevocationCheckFailsClosed(t *testing.T) {
	store, _ := newTestStore(t)
	ctx := context.Background()
	id, err := store.AddDeviceToken(ctx, "laptop", "token-one")
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()

	// Non-throttled path (first use of this id).
	if ok, err := store.noteDeviceUse(cancelled, id); ok || err == nil {
		t.Fatalf("non-throttled path: ok=%v err=%v; want denied with an error", ok, err)
	}
	// Throttled path: a normal lookup primes the throttle, then the check fails.
	if valid, _ := store.LookupDeviceToken(ctx, "token-one"); !valid {
		t.Fatal("token should validate")
	}
	if ok, err := store.noteDeviceUse(cancelled, id); ok || err == nil {
		t.Fatalf("throttled path: ok=%v err=%v; want denied with an error", ok, err)
	}
}

func TestStore_DeviceLookupOnAClosedDatabaseDoesNotAuthenticate(t *testing.T) {
	store, _ := newTestStore(t)
	if _, err := store.AddDeviceToken(context.Background(), "laptop", "token-one"); err != nil {
		t.Fatal(err)
	}
	store.db.Close()
	if valid, err := store.LookupDeviceToken(context.Background(), "token-one"); valid || err == nil {
		t.Fatalf("closed database: valid=%v err=%v; want denied with an error", valid, err)
	}
}
