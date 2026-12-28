package hubapi

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/bitacora-dev/bitacora/internal/transport"
)

// memoryDeviceTokenBackend is intentionally only the default for unit tests
// and callers that do not provide the hub's persistent backend.
type memoryDeviceTokenBackend struct {
	mu      sync.RWMutex
	nextID  int64
	entries []*memoryDeviceToken
}

type memoryDeviceToken struct {
	info    transport.DeviceTokenInfo
	hash    string
	revoked bool
}

func newMemoryDeviceTokenBackend() *memoryDeviceTokenBackend {
	return &memoryDeviceTokenBackend{}
}

func (s *memoryDeviceTokenBackend) AddDeviceToken(_ context.Context, label, token string) (int64, error) {
	hash, err := transport.HashToken(token)
	if err != nil {
		return 0, fmt.Errorf("hashing device token: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	s.entries = append(s.entries, &memoryDeviceToken{
		info: transport.DeviceTokenInfo{ID: s.nextID, Label: label, CreatedAt: time.Now().UTC()},
		hash: hash,
	})
	return s.nextID, nil
}

func (s *memoryDeviceTokenBackend) LookupDeviceToken(ctx context.Context, token string) (bool, error) {
	s.mu.RLock()
	type candidate struct {
		entry *memoryDeviceToken
		hash  string
	}
	var candidates []candidate
	for _, e := range s.entries {
		if !e.revoked {
			candidates = append(candidates, candidate{e, e.hash})
		}
	}
	s.mu.RUnlock()

	for _, c := range candidates {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		match, err := transport.VerifyTokenContext(ctx, token, c.hash)
		if err != nil {
			if transport.AbortsVerification(err) {
				return false, err
			}
			continue
		}
		if match {
			// Re-check under the lock: a revocation that landed during the
			// Argon2id comparison must still win.
			s.mu.Lock()
			defer s.mu.Unlock()
			if c.entry.revoked {
				return false, nil
			}
			now := time.Now().UTC()
			c.entry.info.LastUsedAt = &now
			return true, nil
		}
	}
	return false, nil
}

func (s *memoryDeviceTokenBackend) ListDeviceTokens(context.Context) ([]transport.DeviceTokenInfo, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []transport.DeviceTokenInfo
	for _, e := range s.entries {
		if !e.revoked {
			out = append(out, e.info)
		}
	}
	return out, nil
}

func (s *memoryDeviceTokenBackend) RevokeDeviceToken(_ context.Context, id int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.entries {
		if e.info.ID == id && !e.revoked {
			e.revoked = true
			return true, nil
		}
	}
	return false, nil
}
