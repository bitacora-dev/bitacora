package collector

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// maxBackoffMultiplier caps exponential backoff at 10x the base interval
// (ADR-0007: "×2 hasta un máximo de 10 intervalos").
const maxBackoffMultiplier = 10

// maxConsecutiveTimeouts is how many hard-timeout violations in a row
// disable a collector (ADR-0007: "a la tercera desactiva el collector").
const maxConsecutiveTimeouts = 3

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
type Events interface {
	CollectorDisabled(name, reason string)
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

func effectiveTimeout(interval, configured time.Duration) time.Duration {
	if hard := time.Duration(float64(interval) * 0.8); hard < configured {
		return hard
	}
	return configured
}

func (r *Runtime) runLoop(ctx context.Context, reg Registration, ticker Ticker) {
	defer ticker.Stop()

	var state loopState
	r.triggerMu.RLock()
	trigger := r.triggers[reg.Collector.Name()]
	r.triggerMu.RUnlock()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C():
			if r.collect(ctx, reg, &ticker, &state) {
				return
			}
		case <-trigger.ch:
			disabled := r.collect(ctx, reg, &ticker, &state)
			trigger.mu.Lock()
			trigger.pending = false
			trigger.mu.Unlock()
			if disabled {
				return
			}
		}
	}
}

// loopState is what one collector's loop carries between cycles.
type loopState struct {
	consecutiveErrors   int
	consecutiveTimeouts int
	// abandoned is the result channel of a Collect the runtime stopped
	// waiting for at its deadline and that may still be running. Nil when
	// no such call is outstanding.
	abandoned <-chan error
}

func (r *Runtime) collect(ctx context.Context, reg Registration, ticker *Ticker, state *loopState) (disabled bool) {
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
		r.reportError(reg.Collector.Name(), &TimeoutError{Timeout: timeout})
		if *consecutiveTimeouts >= maxConsecutiveTimeouts {
			r.reportDisabled(reg.Collector.Name(), fmt.Sprintf("exceeded its %s timeout %d times in a row", timeout, maxConsecutiveTimeouts))
			return true
		}

	case err != nil:
		*consecutiveTimeouts = 0
		(*consecutiveErrors)++
		r.reportError(reg.Collector.Name(), err)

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
	}
	return false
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
	collectCtx, cancel := context.WithTimeout(ctx, timeout)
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

func (r *Runtime) reportDisabled(name, reason string) {
	if r.Events != nil {
		r.Events.CollectorDisabled(name, reason)
	}
}

func (r *Runtime) reportRecovered(name string) {
	if r.Events != nil {
		r.Events.CollectorRecovered(name)
	}
}
