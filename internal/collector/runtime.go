package collector

import (
	"context"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"
)

// maxBackoffMultiplier caps exponential backoff at 10x the base interval
// (ADR-0007: "×2 hasta un máximo de 10 intervalos").
const maxBackoffMultiplier = 10

// maxConsecutiveTimeouts is how many hard-timeout violations in a row
// disable a collector (ADR-0007: "a la tercera desactiva el collector").
const maxConsecutiveTimeouts = 3

// Cool-down of a collector disabled at runtime (ADR-0036, amending ADR-0007
// rule 2). The disable is no longer terminal: the first retry comes
// firstRetryWait after it, each failed retry doubles the wait up to
// maxRetryWait, and there is no cap on the number of retries. Every wait is
// spread by ±retryJitter so collectors disabled together do not retry in the
// same instant. A successful retry puts the collector on probation for
// probationCycles clean cycles; a timeout on probation disables it again and
// keeps the doubled wait. Collectors disabled at start-up (missing
// capability, failed Init) never reach the runtime and are never retried.
const (
	firstRetryWait  = 5 * time.Minute
	maxRetryWait    = time.Hour
	retryJitter     = 0.10
	probationCycles = 3
)

// Registration binds a Collector to its scheduling parameters.
type Registration struct {
	Collector Collector
	Interval  time.Duration
	Timeout   time.Duration
}

// Events receives runtime-level lifecycle notifications. The runtime itself
// assumes no event schema; EventReporter is the implementation the agent
// wires in, turning them into journal lines and agent.collector_* events. A
// nil Events reports nothing at all, which is how a collector disabled at
// runtime once went unnoticed for days.
//
// CollectorError receives a *TimeoutError when Collect missed its hard
// timeout, and the collector's own error (or recovered panic) otherwise.
//
// CollectorDisabled is called on every runtime disable: the first one and
// each failed retry (ADR-0036). retryAt is when the runtime will retry the
// collector; the implementation decides how often to report it.
// CollectorRecovered is also called once when a retry succeeds.
type Events interface {
	CollectorDisabled(name, reason string, retryAt time.Time)
	CollectorError(name string, err error)
	CollectorRecovered(name string)
}

// Runtime runs one goroutine per registered collector, each on its own
// ticker, enforcing a hard timeout, panic recovery and exponential backoff
// (ADR-0007).
type Runtime struct {
	Clock  Clock
	Sink   Sink
	Events Events
	// Rand returns a number in [0, 1) that spreads each cool-down by ±10 %
	// (ADR-0036). Nil means math/rand/v2; tests inject a fixed value.
	Rand func() float64

	wg        sync.WaitGroup
	cancel    context.CancelFunc
	triggerMu sync.RWMutex
	triggers  map[string]*collectionTrigger
}

type collectionTrigger struct {
	ch      chan struct{}
	pending bool
	mu      sync.Mutex
}

// Start launches one goroutine per registration and returns immediately.
// Call Close to stop all of them and wait for their exit.
func (r *Runtime) Start(ctx context.Context, registrations []Registration) {
	if r.Clock == nil {
		r.Clock = SystemClock{}
	}
	runCtx, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	r.triggerMu.Lock()
	r.triggers = make(map[string]*collectionTrigger, len(registrations))
	for _, reg := range registrations {
		r.triggers[reg.Collector.Name()] = &collectionTrigger{ch: make(chan struct{}, 1)}
	}
	r.triggerMu.Unlock()
	for _, reg := range registrations {
		reg := reg
		// The ticker is created here, synchronously, so it's already
		// registered with the Clock before Start returns — a test driving
		// a fake Clock can't fire a tick before runLoop is listening for one.
		ticker := r.Clock.NewTicker(reg.Interval)
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			r.runLoop(runCtx, reg, ticker)
		}()
	}
}

// RequestCollection schedules one extra collection for name without waiting
// for it. Requests received while an extra collection is pending or running
// are coalesced, so an event burst cannot make a slow collector repeat work.
func (r *Runtime) RequestCollection(name string) {
	r.triggerMu.RLock()
	trigger := r.triggers[name]
	r.triggerMu.RUnlock()
	if trigger == nil {
		return
	}

	trigger.mu.Lock()
	defer trigger.mu.Unlock()
	if trigger.pending {
		return
	}
	trigger.pending = true
	select {
	case trigger.ch <- struct{}{}:
	default:
		// pending keeps the request coalesced if the loop has not observed it yet.
	}
}

// Close stops every collector loop and waits for them to exit.
func (r *Runtime) Close() {
	if r.cancel != nil {
		r.cancel()
	}
	r.wg.Wait()
	r.triggerMu.Lock()
	r.triggers = nil
	r.triggerMu.Unlock()
}

// effectiveTimeout is ADR-0007 rule 2: the hard timeout is
// min(interval × 0.8, configured timeout).
func effectiveTimeout(interval, configured time.Duration) time.Duration {
	if hard := time.Duration(float64(interval) * 0.8); hard < configured {
		return hard
	}
	return configured
}

func (r *Runtime) runLoop(ctx context.Context, reg Registration, ticker Ticker) {
	// ticker is replaced on backoff, recovery and cool-down; the deferred
	// closure stops whichever one is current when the loop exits.
	defer func() { ticker.Stop() }()

	var state loopState
	r.triggerMu.RLock()
	trigger := r.triggers[reg.Collector.Name()]
	r.triggerMu.RUnlock()

	for {
		var stop bool
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			stop = r.collect(ctx, reg, &ticker, &state)
		case <-trigger.ch:
			stop = r.collect(ctx, reg, &ticker, &state)
			trigger.clear()
		}
		if !stop {
			continue
		}
		if state.disableReason == "" {
			// The agent is stopping.
			return
		}
		if !r.coolDown(ctx, reg, &ticker, &state, trigger) {
			return
		}
	}
}

// clear marks a coalesced RequestCollection as served.
func (t *collectionTrigger) clear() {
	t.mu.Lock()
	t.pending = false
	t.mu.Unlock()
}

// drop discards a request that arrived while the collector was disabled:
// the retry that ends the cool-down collects anyway.
func (t *collectionTrigger) drop() {
	select {
	case <-t.ch:
	default:
	}
	t.clear()
}

// loopState is what one collector's loop carries between cycles.
type loopState struct {
	consecutiveErrors   int
	consecutiveTimeouts int
	// abandoned is the result channel of a Collect the runtime stopped
	// waiting for at its deadline and that may still be running. Nil when
	// no such call is outstanding.
	abandoned <-chan error
	// disableReason is set when collect disabled the collector (ADR-0007
	// rule 2): the loop then enters its cool-down instead of stopping.
	disableReason string
	// retryWait is the un-jittered cool-down of the latest disable of the
	// current episode, zero when there is none. An episode ends when a
	// recovered collector completes its probation, so the next disable
	// starts again from firstRetryWait (ADR-0036).
	retryWait time.Duration
	// probation counts the clean cycles a collector recovered by a retry
	// still owes; while it is positive a single timeout disables it again.
	probation int
}

func (r *Runtime) collect(ctx context.Context, reg Registration, ticker *Ticker, state *loopState) (stop bool) {
	interval := reg.Interval
	timeout := effectiveTimeout(interval, reg.Timeout)
	err, outcome := r.collectOnce(ctx, reg.Collector, timeout, &state.abandoned)
	consecutiveErrors, consecutiveTimeouts := &state.consecutiveErrors, &state.consecutiveTimeouts

	switch {
	case outcome == collectCancelled:
		// The agent is stopping. Nothing to report and nothing to count:
		// a shutdown is not a collector failure.
		return true

	case outcome == collectTimedOut:
		(*consecutiveTimeouts)++
		if state.probation > 0 {
			// No three-strike allowance on probation (ADR-0036): the
			// collector was just brought back and timed out again.
			state.probation = 0
			state.disableReason = fmt.Sprintf("exceeded its %s timeout during probation after a retry", timeout)
			return true
		}
		r.reportError(reg.Collector.Name(), &TimeoutError{Timeout: timeout})
		if *consecutiveTimeouts >= maxConsecutiveTimeouts {
			state.disableReason = fmt.Sprintf("exceeded its %s timeout %d times in a row", timeout, maxConsecutiveTimeouts)
			return true
		}

	case err != nil:
		*consecutiveTimeouts = 0
		(*consecutiveErrors)++
		r.reportError(reg.Collector.Name(), err)
		if state.probation > 0 {
			// Probation asks for consecutive clean cycles.
			state.probation = probationCycles
		}

		multiplier := 1
		for i := 0; i < *consecutiveErrors; i++ {
			multiplier *= 2
			if multiplier >= maxBackoffMultiplier {
				multiplier = maxBackoffMultiplier
				break
			}
		}
		(*ticker).Stop()
		*ticker = r.Clock.NewTicker(interval * time.Duration(multiplier))

	default:
		hadTimeouts := *consecutiveTimeouts > 0
		*consecutiveTimeouts = 0
		if *consecutiveErrors > 0 || hadTimeouts {
			*consecutiveErrors = 0
			r.reportRecovered(reg.Collector.Name())
			(*ticker).Stop()
			*ticker = r.Clock.NewTicker(interval)
		}
		if state.probation > 0 {
			state.probation--
			if state.probation == 0 {
				state.retryWait = 0
			}
		}
	}
	return false
}

// coolDown runs the retry cycle of a collector collect just disabled
// (ADR-0036). It reports each disable with the instant of the next retry,
// waits on the injected Clock, and retries with one Collect under the same
// hard timeout. It returns true once a retry succeeds — the collector is
// then back on its normal schedule, on probation — and false when the agent
// stops, which is never reported.
func (r *Runtime) coolDown(ctx context.Context, reg Registration, ticker *Ticker, state *loopState, trigger *collectionTrigger) bool {
	name := reg.Collector.Name()
	timeout := effectiveTimeout(reg.Interval, reg.Timeout)
	reason := state.disableReason
	state.disableReason = ""
	(*ticker).Stop()

	for {
		state.retryWait = nextRetryWait(state.retryWait)
		delay := r.jitter(state.retryWait)
		r.reportDisabled(name, reason, r.Clock.Now().Add(delay))
		if !r.sleep(ctx, delay, trigger) {
			return false
		}
		trigger.drop()

		// A retry never starts next to a call abandoned at its deadline
		// that is still running: that is a failed retry, not a wait.
		if state.abandoned != nil {
			select {
			case <-state.abandoned:
				state.abandoned = nil
			default:
				reason = "retry skipped: the previous collection is still running"
				continue
			}
		}

		err, outcome := r.collectOnce(ctx, reg.Collector, timeout, &state.abandoned)
		switch {
		case outcome == collectCancelled:
			return false
		case outcome == collectTimedOut:
			reason = fmt.Sprintf("retry exceeded its %s timeout", timeout)
			continue
		case err != nil:
			reason = "retry failed: " + err.Error()
			continue
		}

		state.consecutiveErrors = 0
		state.consecutiveTimeouts = 0
		state.probation = probationCycles
		r.reportRecovered(name)
		*ticker = r.Clock.NewTicker(reg.Interval)
		return true
	}
}

// nextRetryWait is the cool-down after a disable whose previous cool-down
// in the same episode was prev (zero for the first): 5 minutes, then double,
// never more than an hour.
func nextRetryWait(prev time.Duration) time.Duration {
	if prev <= 0 {
		return firstRetryWait
	}
	if next := prev * 2; next < maxRetryWait {
		return next
	}
	return maxRetryWait
}

// jitter spreads d uniformly over [d × 0.9, d × 1.1).
func (r *Runtime) jitter(d time.Duration) time.Duration {
	random := r.Rand
	if random == nil {
		random = rand.Float64
	}
	factor := 1 - retryJitter + 2*retryJitter*random()
	return time.Duration(float64(d) * factor)
}

// sleep waits d on the injected Clock. Collection requests that arrive in
// the meantime are dropped. It returns false if the agent stops first.
func (r *Runtime) sleep(ctx context.Context, d time.Duration, trigger *collectionTrigger) bool {
	wait := r.Clock.NewTicker(d)
	defer wait.Stop()
	for {
		select {
		case <-ctx.Done():
			return false
		case <-wait.C():
			return true
		case <-trigger.ch:
			trigger.clear()
		}
	}
}

// collectOutcome is how one collectOnce call ended.
type collectOutcome int

const (
	// collectReturned: Collect returned within its deadline; err is its result.
	collectReturned collectOutcome = iota
	// collectTimedOut: the collector's own deadline passed first.
	collectTimedOut
	// collectCancelled: the parent context was cancelled (the agent is
	// stopping). It is neither a timeout nor an error and is never reported.
	collectCancelled
)

// collectOnce runs one Collect call in its own goroutine so a collector
// that ignores context cancellation can't block the scheduler forever, and
// recovers any panic so it never crosses back into runLoop (ADR-0007: un
// pánico en un collector no tumba el agente).
//
// A call that misses its deadline is abandoned, not killed: its goroutine
// keeps running. *abandoned remembers it, and the next cycle first waits for
// that call to return, within the new cycle's own deadline, before starting
// another. Two Collect calls on one collector therefore never run at once
// (collectors keep state between cycles, ADR-0007 rule 7), and a stuck
// collector holds at most one goroutine. If the abandoned call is still
// running at the new deadline, the cycle is one more timeout: the collector
// is still ignoring its cancellation.
//
// Only the collector's own deadline is a timeout. collectCtx is derived from
// ctx, so it is also done when the agent stops; that case is told apart by
// ctx.Err() and returned as collectCancelled, and a call abandoned by a
// shutdown never reports its late result.
func (r *Runtime) collectOnce(ctx context.Context, c Collector, timeout time.Duration, abandoned *<-chan error) (error, collectOutcome) {
	collectCtx, cancel := r.withTimeout(ctx, timeout)
	defer cancel()

	if *abandoned != nil {
		select {
		case <-*abandoned:
			*abandoned = nil
		case <-collectCtx.Done():
			if ctx.Err() != nil {
				return ctx.Err(), collectCancelled
			}
			return collectCtx.Err(), collectTimedOut
		}
	}

	// The cycle's instant is taken here, once, before the collector runs, so
	// everything it emits shares it — see CycleSink. It comes from the
	// injected Clock (ADR-0007), never time.Now().
	sink := r.cycleSink()

	done := make(chan error, 1)
	abandonedResult := make(chan bool, 1)
	go func() {
		var result error
		defer func() {
			if p := recover(); p != nil {
				result = fmt.Errorf("panic in collector: %v", p)
			}
			done <- result
			// A late result that lands after the agent began stopping is
			// part of the shutdown, not something to put in the journal.
			if <-abandonedResult && ctx.Err() == nil {
				if reporter, ok := r.Events.(interface{ CollectorLateResult(string, error) }); ok {
					reporter.CollectorLateResult(c.Name(), result)
				}
			}
		}()
		result = c.Collect(collectCtx, sink)
	}()

	select {
	case err := <-done:
		abandonedResult <- false
		if ctx.Err() != nil {
			// Collect returned, most likely because the agent is stopping
			// and cancelled it; whatever it returned is not a failure.
			return err, collectCancelled
		}
		return err, collectReturned
	case <-collectCtx.Done():
		*abandoned = done
		if ctx.Err() != nil {
			abandonedResult <- false
			return ctx.Err(), collectCancelled
		}
		abandonedResult <- true
		return collectCtx.Err(), collectTimedOut
	}
}

// cycleSink resolves the Sink handed to one Collect call. A Sink that
// implements CycleSink gets a fresh per-cycle view stamped with a single
// instant; any other Sink (test fakes, simple recorders) is passed through
// untouched, so this stays a capability rather than a contract change.
func (r *Runtime) cycleSink() Sink {
	cycle, ok := r.Sink.(CycleSink)
	if !ok || r.Clock == nil {
		return r.Sink
	}
	if scoped := cycle.BeginCycle(r.Clock.Now()); scoped != nil {
		return scoped
	}
	return r.Sink
}

func (r *Runtime) reportError(name string, err error) {
	if r.Events != nil {
		r.Events.CollectorError(name, err)
	}
}

// withTimeout derives the hard-timeout context of one Collect from the
// injected Clock when it owns deadlines (TimeoutClock), so tests drive the
// timeout like every other instant; otherwise from the system timer.
func (r *Runtime) withTimeout(ctx context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if clock, ok := r.Clock.(TimeoutClock); ok {
		return clock.WithTimeout(ctx, timeout)
	}
	return context.WithTimeout(ctx, timeout)
}

func (r *Runtime) reportDisabled(name, reason string, retryAt time.Time) {
	if r.Events != nil {
		r.Events.CollectorDisabled(name, reason, retryAt)
	}
}

func (r *Runtime) reportRecovered(name string) {
	if r.Events != nil {
		r.Events.CollectorRecovered(name)
	}
}
