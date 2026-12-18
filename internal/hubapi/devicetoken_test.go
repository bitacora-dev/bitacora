package hubapi

import (
	"context"
	"testing"
	"time"
)

func TestDeviceTokenStore_ClaimReturnsAWorkingToken(t *testing.T) {
	store := NewDeviceTokenStore()

	code, _, err := store.Start(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	token, ok, err := store.Claim(context.Background(), code, "phone")
	if err != nil || !ok {
		t.Fatalf("expected claim to succeed, ok=%v err=%v", ok, err)
	}
	if valid, err := store.Lookup(context.Background(), token); err != nil || !valid {
		t.Fatalf("claimed token does not authenticate: valid=%v err=%v", valid, err)
	}
	devices, err := store.List(context.Background())
	if err != nil || len(devices) != 1 || devices[0].Label != "phone" {
		t.Fatalf("List = %+v, %v; want the one claimed device labelled phone", devices, err)
	}
}

func TestDeviceTokenStore_ClaimIsSingleUse(t *testing.T) {
	store := NewDeviceTokenStore()

	code, _, err := store.Start(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if _, ok, _ := store.Claim(context.Background(), code, ""); !ok {
		t.Fatal("expected first claim to succeed")
	}
	if _, ok, _ := store.Claim(context.Background(), code, ""); ok {
		t.Fatal("expected second claim of the same code to fail")
	}
	if devices, _ := store.List(context.Background()); len(devices) != 1 {
		t.Fatalf("a repeated claim created %d devices, want 1", len(devices))
	}
}

func TestDeviceTokenStore_ClaimRejectsUnknownCode(t *testing.T) {
	store := NewDeviceTokenStore()

	if _, ok, _ := store.Claim(context.Background(), "no-such-code", ""); ok {
		t.Fatal("expected an unknown pairing code not to resolve")
	}
}

func TestDeviceTokenStore_ClaimRejectsExpiredCode(t *testing.T) {
	store := NewDeviceTokenStore()

	code, _, err := store.Start(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	store.pmu.Lock()
	store.pairings[code].expiresAt = time.Now().Add(-time.Second)
	store.pmu.Unlock()

	if _, ok, _ := store.Claim(context.Background(), code, ""); ok {
		t.Fatal("expected an expired pairing code not to resolve")
	}
	if devices, _ := store.List(context.Background()); len(devices) != 0 {
		t.Fatalf("an expired pairing left %d device(s) behind", len(devices))
	}
}

func TestDeviceTokenStore_LookupRejectsUnknownToken(t *testing.T) {
	store := NewDeviceTokenStore()

	ok, err := store.Lookup(context.Background(), "not-a-real-token")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ok {
		t.Fatal("expected an unknown token not to resolve")
	}
}

func TestDeviceTokenStore_RevokeStopsTheTokenAtOnce(t *testing.T) {
	store := NewDeviceTokenStore()
	token := pairDevice(t, store)
	devices, _ := store.List(context.Background())
	if len(devices) != 1 {
		t.Fatalf("List = %+v, want one device", devices)
	}

	revoked, err := store.Revoke(context.Background(), devices[0].ID)
	if err != nil || !revoked {
		t.Fatalf("Revoke = %v, %v; want true", revoked, err)
	}
	if valid, _ := store.Lookup(context.Background(), token); valid {
		t.Fatal("a revoked token still authenticates")
	}
	if again, _ := store.Revoke(context.Background(), devices[0].ID); again {
		t.Fatal("revoking twice reported a second revocation")
	}
	if left, _ := store.List(context.Background()); len(left) != 0 {
		t.Fatalf("revoked device still listed: %+v", left)
	}
}
