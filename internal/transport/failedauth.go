package transport

import (
	"math"
	"sync"
	"time"

	"github.com/bitacora-dev/bitacora/internal/websecurity"
)

const (
	// DefaultFailedAuthBurst is how many failed token checks one client
	// address may rack up before further attempts are refused. A legitimate
	// agent fails only when its credential was revoked or mistyped and then
	// retries with exponential backoff (at least 1 s, at most 1 min), so even
	// a few dozen misconfigured agents behind one NAT stay far below this.
	DefaultFailedAuthBurst = 20
	// DefaultFailedAuthRefill is the time to earn one failure back: 30 failed
	// checks per minute sustained per address, each of which costs one Argon2id
	// per stored credential.
	DefaultFailedAuthRefill = 2 * time.Second

	// maxFailedAuthTracked bounds the table so a spread of source addresses
	// cannot grow it without limit. Past it, idle entries are dropped and, if
	// the table is still full, a new address goes untracked (the process-wide
	// Argon2id gate still bounds the work).
	maxFailedAuthTracked = 10_000
)

// FailedAuthLimiter throttles clients that keep presenting tokens that do not
// verify, before any further Argon2id work is done for them. A client whose
// tokens verify never keeps budget spent (see Reserve).
//
// Keys are whatever the caller trusts as a client identity; the hub passes the
// address websecurity resolves (the socket peer unless it is a configured
// trusted proxy).
type FailedAuthLimiter struct {
	burst  float64
	refill time.Duration
	now    func() time.Time

	mu      sync.Mutex
	clients map[string]*failedAuthBucket
}

type failedAuthBucket struct {
	tokens float64 // failures still allowed
	last   time.Time
}

// NewFailedAuthLimiter allows burst failures per key, regaining one per refill.
func NewFailedAuthLimiter(burst int, refill time.Duration) *FailedAuthLimiter {
	return &FailedAuthLimiter{
		burst:   float64(burst),
		refill:  refill,
		now:     time.Now,
		clients: make(map[string]*failedAuthBucket),
	}
}

// Reserve atomically spends one unit of key's budget before the expensive
// check runs and reports whether there was one. Spending first, rather than
// checking and recording afterwards, is what keeps parallel requests from
// overshooting the budget. The caller must Refund when the check succeeds or
// ends without a verdict (saturated, cancelled, storage error): only a token
// that was actually verified and rejected keeps its unit spent. An empty key
// is never limited.
func (l *FailedAuthLimiter) Reserve(key string) bool {
	key = limiterKey(key)
	if key == "" {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.clients[key]
	if !ok {
		if len(l.clients) >= maxFailedAuthTracked {
			l.sweepLocked()
			if len(l.clients) >= maxFailedAuthTracked {
				return true // untracked; the Argon2id gates still bound the work
			}
		}
		b = &failedAuthBucket{tokens: l.burst, last: l.now()}
		l.clients[key] = b
	}
	l.refillLocked(b)
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// Refund returns a unit taken by a successful Reserve.
func (l *FailedAuthLimiter) Refund(key string) {
	key = limiterKey(key)
	if key == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if b, ok := l.clients[key]; ok {
		b.tokens = math.Min(b.tokens+1, l.burst)
	}
}

// limiterKey groups IPv6 addresses by /64 (see websecurity.ThrottleGroup).
func limiterKey(key string) string { return websecurity.ThrottleGroup(key) }

// RetryAfter is how long until key has budget for another attempt.
func (l *FailedAuthLimiter) RetryAfter(key string) time.Duration {
	key = limiterKey(key)
	l.mu.Lock()
	defer l.mu.Unlock()
	b, ok := l.clients[key]
	if !ok {
		return 0
	}
	l.refillLocked(b)
	if b.tokens >= 1 {
		return 0
	}
	return time.Duration((1 - b.tokens) * float64(l.refill))
}

func (l *FailedAuthLimiter) refillLocked(b *failedAuthBucket) {
	now := l.now()
	if elapsed := now.Sub(b.last); elapsed > 0 {
		b.tokens += float64(elapsed) / float64(l.refill)
		if b.tokens > l.burst {
			b.tokens = l.burst
		}
		b.last = now
	}
}

// sweepLocked drops every entry that has fully refilled: it is
// indistinguishable from an address never seen.
func (l *FailedAuthLimiter) sweepLocked() {
	for key, b := range l.clients {
		l.refillLocked(b)
		if b.tokens >= l.burst {
			delete(l.clients, key)
		}
	}
}
