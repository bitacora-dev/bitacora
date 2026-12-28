package hubapi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/bitacora-dev/bitacora/internal/transport"
)

// pairingTTL bounds how long a QR pairing code stays claimable (ADR-0014).
const pairingTTL = 5 * time.Minute

// DeviceTokenBackend stores device-token hashes independently of ingest
// credentials, which must remain bound to a host_id.
type DeviceTokenBackend interface {
	// AddDeviceToken persists the hash of a token that is being handed to a
	// device right now, and returns the new row's id.
	AddDeviceToken(ctx context.Context, label, plaintextToken string) (int64, error)
	// LookupDeviceToken reports whether token matches an active (not revoked)
	// device token. It reads the store on every call, so a revocation is
	// effective on the very next request.
	LookupDeviceToken(ctx context.Context, token string) (bool, error)
	// ListDeviceTokens returns the active device tokens, oldest first.
	ListDeviceTokens(ctx context.Context) ([]transport.DeviceTokenInfo, error)
	// RevokeDeviceToken retires a device token. It reports false when no
	// active token has that id.
	RevokeDeviceToken(ctx context.Context, id int64) (bool, error)
}

// DeviceTokenStore holds device tokens (ADR-0014: "token de dispositivo,
// distinto del token de agente ... transferible por código QR"). Unlike
// transport.MemoryTokenStore, device tokens aren't bound to a host_id —
// the pairing QR path is meant to authenticate a browser/PWA reading the
// hub, not an agent writing to a specific host.
//
// Lookup mirrors transport.MemoryTokenStore: hashes can't be indexed, so
// it linearly scans and verifies each with Argon2id.
type DeviceTokenStore struct {
	backend DeviceTokenBackend

	pmu      sync.Mutex
	pairings map[string]*pairing
}

// pairing is the in-memory half of a QR pairing. The token exists only here
// until it is claimed: nothing about it reaches the backend before then, so
// an abandoned pairing leaves no usable hash behind.
type pairing struct {
	token     string
	expiresAt time.Time
}

// NewDeviceTokenStore returns an empty store. Without a backend it uses an
// in-memory backend, which keeps isolated API tests lightweight. Production
// injects the SQLite-backed implementation when constructing the hub.
func NewDeviceTokenStore(backend ...DeviceTokenBackend) *DeviceTokenStore {
	b := DeviceTokenBackend(newMemoryDeviceTokenBackend())
	if len(backend) > 0 && backend[0] != nil {
		b = backend[0]
	}
	return &DeviceTokenStore{backend: b, pairings: make(map[string]*pairing)}
}

// Lookup implements the same linear-scan-and-verify pattern as
// transport.MemoryTokenStore.Lookup.
func (s *DeviceTokenStore) Lookup(ctx context.Context, token string) (bool, error) {
	return s.backend.LookupDeviceToken(ctx, token)
}

// List returns the active device tokens.
func (s *DeviceTokenStore) List(ctx context.Context) ([]transport.DeviceTokenInfo, error) {
	return s.backend.ListDeviceTokens(ctx)
}

// Revoke retires the device token with this id.
func (s *DeviceTokenStore) Revoke(ctx context.Context, id int64) (bool, error) {
	return s.backend.RevokeDeviceToken(ctx, id)
}

// Start begins a pairing: it mints a fresh device token and files it, with a
// single-use, TTL-bounded record, under a short code meant to be embedded in
// a QR URL. The token is not persisted until Claim.
func (s *DeviceTokenStore) Start(ctx context.Context) (code string, expiresAt time.Time, err error) {
	codeBytes := make([]byte, 4)
	if _, err = rand.Read(codeBytes); err != nil {
		return "", time.Time{}, fmt.Errorf("generating pairing code: %w", err)
	}
	code = hex.EncodeToString(codeBytes)

	tokenBytes := make([]byte, 32)
	if _, err = rand.Read(tokenBytes); err != nil {
		return "", time.Time{}, fmt.Errorf("generating device token: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(tokenBytes)

	expiresAt = time.Now().Add(pairingTTL)

	s.pmu.Lock()
	defer s.pmu.Unlock()
	s.gcLocked()
	s.pairings[code] = &pairing{token: token, expiresAt: expiresAt}

	return code, expiresAt, nil
}

// Claim resolves a pairing code to its device token exactly once, persisting
// the token's hash at that moment. A missing, expired, or already-claimed
// code all report ok=false — nothing here distinguishes the reason, so an
// attacker probing codes can't tell "wrong" from "used up". A storage error
// leaves the pairing claimable so the caller can retry within the TTL.
func (s *DeviceTokenStore) Claim(ctx context.Context, code, label string) (token string, ok bool, err error) {
	s.pmu.Lock()
	defer s.pmu.Unlock()
	s.gcLocked()

	p, found := s.pairings[code]
	if !found || time.Now().After(p.expiresAt) {
		return "", false, nil
	}
	if _, err := s.backend.AddDeviceToken(ctx, label, p.token); err != nil {
		return "", false, fmt.Errorf("storing device token: %w", err)
	}
	delete(s.pairings, code)
	return p.token, true, nil
}

// gcLocked drops expired pairing records. Called from Start and Claim, both
// of which already hold pmu; there's no background goroutine (low-traffic
// single-maintainer tool, per ADR-0014's context).
func (s *DeviceTokenStore) gcLocked() {
	now := time.Now()
	for code, p := range s.pairings {
		if now.After(p.expiresAt) {
			delete(s.pairings, code)
		}
	}
}
