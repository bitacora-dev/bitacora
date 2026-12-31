package collector

import (
	"context"
	"errors"
	goruntime "runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// Tests here that still use real timers — the hard timeout of a Runtime whose
// clock is a fakeClock (context.WithTimeout), or a time.Sleep that lets the
// runtime act on a tick — run inside a testing/synctest bubble. Time in a
// bubble moves only once every goroutine in it is durably blocked, so a sleep
// returns after the runtime has settled instead of racing it, and a deadline
// never fires before collectOnce is waiting on it. On a loaded host neither
// outcome then depends on how long the scheduler took.

// fakeTicker lets a test fire ticks on demand instead of waiting on real time.
type fakeTicker struct {
	ch chan time.Time
}

func newFakeTicker() *fakeTicker { return &fakeTicker{ch: make(chan time.Time, 1)} }

func (f *fakeTicker) C() <-chan time.Time { return f.ch }
func (f *fakeTicker) Stop()               {}

// fakeClock hands out fakeTickers and remembers every one it created, so a
// test can advance a collector's schedule deterministically.
type fakeClock struct {
	mu      sync.Mutex
	tickers []*fakeTicker
}

func (f *fakeClock) Now() time.Time { return time.Time{} }

func (f *fakeClock) NewTicker(d time.Duration) Ticker {
	t := newFakeTicker()
	f.mu.Lock()
	f.tickers = append(f.tickers, t)
	f.mu.Unlock()
	return t
}

// tick fires every ticker ever created. Only the one currently being read
// by runLoop has any effect; sends are non-blocking so retired tickers
// never stall this call.
func (f *fakeClock) tick() {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, t := range f.tickers {
		select {
		case t.ch <- time.Now():
		default:
		}
	}
}

// scriptedCollector lets each test control exactly what Collect does.
type scriptedCollector struct {
	name    string
	collect func(ctx context.Context) error
}

func (c *scriptedCollector) Name() string                                  { return c.name }
func (c *scriptedCollector) Requires() []Capability                        { return nil }
func (c *scriptedCollector) Init(context.Context, Config, *HostInfo) error { return nil }
func (c *scriptedCollector) Close() error                                  { return nil }
func (c *scriptedCollector) Collect(ctx context.Context, sink Sink) error {
	return c.collect(ctx)
}

type noopSink struct{}

func (noopSink) Gauge(string, float64, Labels)   {}
func (noopSink) Counter(string, float64, Labels) {}
func (noopSink) Event(Event)                     {}
func (noopSink) LogLines(string, []LogLine)      {}
func (noopSink) Inventory(Inventory)             {}

type recordingEvents struct {
	mu        sync.Mutex
	errors    []string
	disabled  []string
	recovered []string
}

func (r *recordingEvents) CollectorError(name string, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errors = append(r.errors, name)
}

func (r *recordingEvents) CollectorDisabled(name, reason string, _ time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.disabled = append(r.disabled, name)
}

func (r *recordingEvents) CollectorRecovered(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recovered = append(r.recovered, name)
}

func (r *recordingEvents) counts() (errs, disabled, recovered int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.errors), len(r.disabled), len(r.recovered)
}

func TestRuntime_HardTimeoutDisablesAfterThreeStrikes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &fakeClock{}
		events := &recordingEvents{}
		unblock := make(chan struct{})
		defer close(unblock)

		c := &scriptedCollector{
			name: "stuck",
			collect: func(ctx context.Context) error {
				// Ignores ctx cancellation on purpose: this is exactly the
				// misbehaving collector ADR-0007 says the hard timeout must
				// contain.
				<-unblock
				return nil
			},
		}

		rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: events}
		rt.Start(context.Background(), []Registration{{
			Collector: c,
			Interval:  50 * time.Millisecond,
			Timeout:   10 * time.Millisecond,
		}})
		defer rt.Close()

		for i := 0; i < 3; i++ {
			clock.tick()
			time.Sleep(30 * time.Millisecond)
		}

		errs, disabled, _ := events.counts()
		if errs < 3 {
			t.Fatalf("expected at least 3 timeout errors reported, got %d", errs)
		}
		if disabled != 1 {
			t.Fatalf("expected collector to be disabled once after 3 timeouts, got %d disables", disabled)
		}
	})
}

func TestRuntime_PanicIsRecoveredAndReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &fakeClock{}
		events := &recordingEvents{}

		c := &scriptedCollector{
			name: "panicky",
			collect: func(ctx context.Context) error {
				panic("boom")
			},
		}

		rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: events}
		rt.Start(context.Background(), []Registration{{
			Collector: c,
			Interval:  50 * time.Millisecond,
			Timeout:   50 * time.Millisecond,
		}})
		defer rt.Close()

		clock.tick()
		time.Sleep(30 * time.Millisecond)

		errs, _, _ := events.counts()
		if errs != 1 {
			t.Fatalf("expected exactly 1 reported error from the panic, got %d", errs)
		}
	})
}

func TestRuntime_BackoffThenRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &fakeClock{}
		events := &recordingEvents{}

		failing := true
		c := &scriptedCollector{
			name: "flaky",
			collect: func(ctx context.Context) error {
				if failing {
					return errors.New("boom")
				}
				return nil
			},
		}

		rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: events}
		rt.Start(context.Background(), []Registration{{
			Collector: c,
			Interval:  50 * time.Millisecond,
			Timeout:   50 * time.Millisecond,
		}})
		defer rt.Close()

		// Two failures trigger backoff (new tickers get created internally).
		clock.tick()
		time.Sleep(20 * time.Millisecond)
		clock.tick()
		time.Sleep(20 * time.Millisecond)

		errs, _, recovered := events.counts()
		if errs != 2 {
			t.Fatalf("expected 2 errors before recovery, got %d", errs)
		}
		if recovered != 0 {
			t.Fatalf("expected no recovery yet, got %d", recovered)
		}

		failing = false
		clock.tick()
		time.Sleep(20 * time.Millisecond)

		_, _, recovered = events.counts()
		if recovered != 1 {
			t.Fatalf("expected exactly 1 recovery event, got %d", recovered)
		}
	})
}

func TestRuntime_CloseLeavesNoGoroutineLeak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &fakeClock{}
		c := &scriptedCollector{
			name: "well-behaved",
			collect: func(ctx context.Context) error {
				return nil
			},
		}

		before := goruntime.NumGoroutine()

		rt := &Runtime{Clock: clock, Sink: noopSink{}}
		rt.Start(context.Background(), []Registration{{
			Collector: c,
			Interval:  10 * time.Millisecond,
			Timeout:   10 * time.Millisecond,
		}})

		clock.tick()
		time.Sleep(20 * time.Millisecond)

		rt.Close()

		// Scheduling goroutines can take a moment to unwind; poll briefly
		// instead of asserting instantly.
		deadline := time.Now().Add(500 * time.Millisecond)
		for {
			after := goruntime.NumGoroutine()
			if after <= before+1 { // small slack for the Go runtime's own bookkeeping
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("goroutine leak after Close(): before=%d after=%d", before, after)
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
}

func TestRuntime_RequestCollectionCoalescesWhileCollectionRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &fakeClock{}
		started := make(chan struct{}, 1)
		finish := make(chan struct{})
		completed := make(chan struct{}, 1)
		var calls atomic.Int32
		c := &scriptedCollector{
			name: "pkgupdates",
			collect: func(context.Context) error {
				calls.Add(1)
				started <- struct{}{}
				<-finish
				completed <- struct{}{}
				return nil
			},
		}

		rt := &Runtime{Clock: clock, Sink: noopSink{}}
		rt.Start(context.Background(), []Registration{{Collector: c, Interval: time.Hour, Timeout: time.Minute}})
		defer rt.Close()

		rt.RequestCollection("pkgupdates")
		<-started
		rt.RequestCollection("pkgupdates")
		close(finish)
		<-completed

		time.Sleep(20 * time.Millisecond)
		if got := calls.Load(); got != 1 {
			t.Fatalf("collection calls = %d, want 1 after coalesced request", got)
		}
	})
}

// A Collect the runtime abandoned at its deadline keeps running in its
// goroutine. Starting the next cycle's Collect next to it would run two
// calls on the same collector state at once (a data race on cpu's previous
// sample, for instance) and pile up one leaked goroutine per timeout. The
// runtime waits for the abandoned call instead; if it is still running at
// the next deadline, that cycle is one more timeout (ADR-0007, rule 2).
func TestRuntime_AbandonedCollectNeverOverlapsTheNextOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		returned := make(chan struct{})
		c := &scriptedCollector{name: "cpu", collect: func(context.Context) error {
			calls.Add(1)
			<-release
			close(returned)
			return nil
		}}
		rt := &Runtime{Clock: &fakeClock{}, Sink: noopSink{}}
		var abandoned <-chan error
		for i := 0; i < 3; i++ {
			if _, outcome := rt.collectOnce(context.Background(), c, time.Millisecond, &abandoned); outcome != collectTimedOut {
				t.Fatal("expected timeout")
			}
		}
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
		close(release)
		<-returned
	})
}

func TestRuntime_AbandonedCollectThatFinishesLetsTheNextCycleRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls atomic.Int32
		release := make(chan struct{})
		returned := make(chan struct{})
		c := &scriptedCollector{name: "diskio", collect: func(context.Context) error {
			if calls.Add(1) == 1 {
				<-release
				close(returned)
			}
			return nil
		}}
		rt := &Runtime{Clock: &fakeClock{}, Sink: noopSink{}}
		var abandoned <-chan error
		if _, outcome := rt.collectOnce(context.Background(), c, time.Millisecond, &abandoned); outcome != collectTimedOut {
			t.Fatal("expected timeout")
		}
		close(release)
		<-returned
		if err, outcome := rt.collectOnce(context.Background(), c, time.Second, &abandoned); outcome != collectReturned || err != nil {
			t.Fatalf("fresh call: outcome=%v err=%v", outcome, err)
		}
		if calls.Load() != 2 {
			t.Fatalf("calls = %d, want 2", calls.Load())
		}
	})
}
