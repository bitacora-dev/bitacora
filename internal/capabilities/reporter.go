package capabilities

import (
	"context"
	"errors"
	"math/rand"
	"net/http"
	"time"
)

// Delivery timing of the capability manifest (ADR-0004).
const (
	// DefaultManifestInitialBackoff is the first wait after a transient
	// failure (hub unreachable, 5xx, 408, 429). It doubles per attempt.
	DefaultManifestInitialBackoff = 5 * time.Second
	// DefaultManifestMaxBackoff caps the fast retries: a hub that is down
	// during a rollout gets the manifest within five minutes of coming back.
	DefaultManifestMaxBackoff = 5 * time.Minute
	// DefaultManifestResendInterval is the slow interval: the re-send after
	// a delivery (so a hub whose data was reset gets the manifest back
	// without restarting the agent), and the retry after a refusal that
	// resending the same manifest cannot fix quickly, such as the 404 of a
	// hub older than the manifest route. One small JSON POST per hour.
	DefaultManifestResendInterval = time.Hour
	// DefaultManifestSendTimeout bounds one attempt.
	DefaultManifestSendTimeout = 10 * time.Second
)

// ManifestSender is what Reporter needs from Client.
type ManifestSender interface {
	Send(ctx context.Context, m Manifest) error
}

// Reporter delivers one manifest to the hub for the life of the agent: it
// retries with a capped exponential backoff until the first 2xx, then
// re-sends it at the slow interval. It logs one line per change of delivery
// state, never one per attempt, and never stops the agent: collection goes
// on whatever the hub answers.
type Reporter struct {
	Sender   ManifestSender
	Manifest Manifest
	Logf     func(format string, args ...any)

	// Zero values select the Default* constants.
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	ResendInterval time.Duration
	SendTimeout    time.Duration

	// Test hooks. Jitter spreads every wait (the backoff and the slow
	// interval) so agents restarted together do not send in lockstep; Wait sleeps for d unless ctx ends first and
	// reports whether the wait completed.
	Jitter func(time.Duration) time.Duration
	Wait   func(ctx context.Context, d time.Duration) bool
}

type deliveryState int

const (
	stateUnknown deliveryState = iota
	stateDelivered
	stateRetrying
	stateUnsupported
	stateRefused
)

// Run sends the manifest until ctx is cancelled.
func (r *Reporter) Run(ctx context.Context) {
	initial := orDefault(r.InitialBackoff, DefaultManifestInitialBackoff)
	maxBackoff := orDefault(r.MaxBackoff, DefaultManifestMaxBackoff)
	slow := orDefault(r.ResendInterval, DefaultManifestResendInterval)
	timeout := orDefault(r.SendTimeout, DefaultManifestSendTimeout)
	jitter, wait, logf := r.Jitter, r.Wait, r.Logf
	if jitter == nil {
		jitter = spread
	}
	if wait == nil {
		wait = sleepCtx
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}

	state := stateUnknown
	var refusedCode int
	backoff := initial
	for ctx.Err() == nil {
		sendCtx, cancel := context.WithTimeout(ctx, timeout)
		err := r.Sender.Send(sendCtx, r.Manifest)
		cancel()
		if ctx.Err() != nil {
			return
		}

		next, code := classify(err)
		// Every wait is spread, the slow one too, so agents started
		// together do not reach the hub in the same instant every hour.
		var delay time.Duration
		if next == stateRetrying {
			delay = jitter(backoff)
			backoff = min(backoff*2, maxBackoff)
		} else {
			delay = jitter(slow)
			backoff = initial
		}
		if next != state || (next == stateRefused && code != refusedCode) {
			switch next {
			case stateDelivered:
				logf("manifest delivered to hub")
			case stateRetrying:
				logf("sending manifest to hub: %v; retrying with backoff up to %s", err, maxBackoff)
			case stateUnsupported:
				logf("hub does not accept manifests (404, hub older than the manifest route); asking again every %s", slow)
			case stateRefused:
				logf("sending manifest to hub: %v; asking again every %s", err, slow)
			}
			state, refusedCode = next, code
		}
		if !wait(ctx, delay) {
			return
		}
	}
}

// classify maps a Send result to the delivery state it puts the reporter in.
func classify(err error) (deliveryState, int) {
	if err == nil {
		return stateDelivered, 0
	}
	var statusErr *StatusError
	if !errors.As(err, &statusErr) {
		return stateRetrying, 0
	}
	switch code := statusErr.Code; {
	case code == http.StatusNotFound:
		return stateUnsupported, code
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500:
		return stateRetrying, 0
	default:
		return stateRefused, code
	}
}

func orDefault(d, def time.Duration) time.Duration {
	if d <= 0 {
		return def
	}
	return d
}

// spread returns a duration in [d/2, d], like the outbound buffer's retries.
func spread(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	half := d / 2
	return half + time.Duration(rand.Int63n(int64(half)+1))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
