package main

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
)

// The hard timeout of the 10 s class is ADR-0007's cap, interval × 0.8
// (rule 2), not the 5 s the agent used to hardcode; no interval moves.
func TestBuildRegistry_HardTimeoutIsTheADR0007Cap(t *testing.T) {
	reg := buildRegistry(nil)
	for _, name := range []string{"cpu", "memory", "diskio", "hostvitals", "network", "journald", "hwmon"} {
		interval, timeout, ok := reg.Schedule(name)
		if !ok {
			t.Fatalf("%s is not registered", name)
		}
		if interval != 10*time.Second {
			t.Errorf("%s interval = %s, want the unchanged 10s", name, interval)
		}
		if timeout != 8*time.Second {
			t.Errorf("%s hard timeout = %s, want 8s (ADR-0007: interval × 0.8)", name, timeout)
		}
	}
}

// TestResourceBudget_RetryPath extends the ADR-0024 budget evidence to the
// cool-down retry of ADR-0036. For every production registration it drives
// the runtime on a fake clock through a runtime disable and 48 hours of
// failed retries, and checks the worst-case extra cost: three retries in the
// first hour after the disable, then at most one an hour, each a single
// Collect under the collector's hard timeout, never two calls of one
// collector at once. TestResourceBudget measures the steady state; this is
// the bound on what the retry path adds to it.
func TestResourceBudget_RetryPath(t *testing.T) {
	reg := buildRegistry(nil)
	for _, name := range reg.Names() {
		interval, timeout, _ := reg.Schedule(name)
		t.Run(name, func(t *testing.T) {
			retries, firstHour, maxPerHour, maxInFlight := runRetryBudget(t, name, interval, timeout)
			if retries != 50 {
				t.Errorf("retries in 48 h = %d, want 50", retries)
			}
			if firstHour != 3 {
				t.Errorf("retries in the first hour = %d, want 3 (5, 15 and 35 min)", firstHour)
			}
			if maxPerHour > 1 {
				t.Errorf("retries in one later hour = %d, want at most 1", maxPerHour)
			}
			if maxInFlight != 1 {
				t.Errorf("concurrent Collect calls = %d, want 1", maxInFlight)
			}
			t.Logf("interval %s (%.2f collections/h when healthy); retry path: %d attempts in 48 h, ≤ 1/h after the first hour, each bounded by %s",
				interval, time.Hour.Seconds()/interval.Seconds(), retries, effectiveHardTimeout(interval, timeout))
		})
	}
}

func effectiveHardTimeout(interval, timeout time.Duration) time.Duration {
	if hard := time.Duration(float64(interval) * 0.8); hard < timeout {
		return hard
	}
	return timeout
}

func runRetryBudget(t *testing.T, name string, interval, timeout time.Duration) (retries, firstHour, maxPerHour int, maxInFlight int32) {
	t.Helper()
	clock := newBudgetClock()
	events := &budgetEvents{calls: make(chan string, 1024)}
	c := &budgetCollector{name: name, release: make(chan struct{}), returned: make(chan struct{}, 1024)}
	rt := &collector.Runtime{Clock: clock, Sink: &concurrentSink{}, Events: events, Rand: func() float64 { return 0.5 }}
	ctx, cancel := context.WithCancel(context.Background())
	rt.Start(ctx, []collector.Registration{{Collector: c, Interval: interval, Timeout: timeout}})
	defer func() {
		cancel()
		rt.Close()
	}()
	clock.next(t, budgetTicker)

	hard := effectiveHardTimeout(interval, timeout)
	var sinceTick time.Duration
	for i := 0; i < 3; i++ {
		clock.Advance(interval - sinceTick)
		clock.next(t, budgetDeadline)
		clock.Advance(hard)
		sinceTick = hard
		events.wait(t, "error")
	}
	events.wait(t, "disabled")
	disabledAt := clock.Now()
	wait := clock.next(t, budgetTicker)
	// Release the call abandoned at its deadline and wait until the runtime
	// has published its result, not just until Collect returned: collectOnce
	// sends on its done channel after Collect returns, and a cool-down that
	// ends in between finds the call still running and skips the retry
	// (runtime.go, coolDown). The runtime reports CollectorLateResult only
	// after that send, so from here the first retry always runs.
	close(c.release)
	recv(t, c.returned, "return of the abandoned Collect")
	events.wait(t, "late")

	perHour := map[int]int{}
	for clock.Now().Add(wait).Sub(disabledAt) <= 48*time.Hour {
		clock.Advance(wait)
		clock.next(t, budgetDeadline)
		recv(t, c.returned, "return of the retry's Collect")
		events.wait(t, "disabled")
		wait = clock.next(t, budgetTicker)
		retries++
		perHour[int(clock.Now().Sub(disabledAt)/time.Hour)]++
	}
	firstHour = perHour[0]
	for hour, n := range perHour {
		if hour > 1 && n > maxPerHour {
			maxPerHour = n
		}
	}
	return retries, firstHour, maxPerHour, c.maxInFlight.Load()
}

type budgetKind int

const (
	budgetTicker budgetKind = iota
	budgetDeadline
)

func (k budgetKind) String() string {
	if k == budgetTicker {
		return "ticker"
	}
	return "deadline"
}

// budgetHarnessGuard bounds every wait on a runtime event. It never decides
// an outcome: the harness moves the fake clock only after the event it
// waits for (a ticker or deadline armed, a lifecycle call, an abandoned
// result published), so the guard only turns a runtime that never gets
// there into a failure with a message instead of a hang.
const budgetHarnessGuard = 30 * time.Second

type budgetArmed struct {
	kind budgetKind
	d    time.Duration
}

// budgetClock is a collector.Clock and collector.TimeoutClock whose time
// moves only on Advance; every ticker and deadline it hands out is announced
// on armed.
type budgetClock struct {
	mu        sync.Mutex
	now       time.Time
	tickers   []*budgetTick
	deadlines []*budgetDeadlineEntry
	armed     chan budgetArmed
}

type budgetTick struct {
	clock   *budgetClock
	ch      chan time.Time
	period  time.Duration
	next    time.Time
	stopped bool
}

type budgetDeadlineEntry struct {
	at     time.Time
	cancel context.CancelCauseFunc
	done   bool
}

func newBudgetClock() *budgetClock {
	return &budgetClock{now: time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC), armed: make(chan budgetArmed, 4096)}
}

func (c *budgetClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *budgetClock) NewTicker(d time.Duration) collector.Ticker {
	c.mu.Lock()
	tick := &budgetTick{clock: c, ch: make(chan time.Time, 1), period: d, next: c.now.Add(d)}
	c.tickers = append(c.tickers, tick)
	c.mu.Unlock()
	c.armed <- budgetArmed{kind: budgetTicker, d: d}
	return tick
}

func (c *budgetClock) WithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	c.mu.Lock()
	entry := &budgetDeadlineEntry{at: c.now.Add(d), cancel: cancel}
	c.deadlines = append(c.deadlines, entry)
	c.mu.Unlock()
	c.armed <- budgetArmed{kind: budgetDeadline, d: d}
	return ctx, func() {
		c.mu.Lock()
		entry.done = true
		c.mu.Unlock()
		cancel(context.Canceled)
	}
}

func (c *budgetClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for _, tick := range c.tickers {
		if tick.stopped || tick.next.After(c.now) {
			continue
		}
		select {
		case tick.ch <- c.now:
		default:
		}
		for !tick.next.After(c.now) {
			tick.next = tick.next.Add(tick.period)
		}
	}
	for _, entry := range c.deadlines {
		if !entry.done && !entry.at.After(c.now) {
			entry.done = true
			entry.cancel(context.DeadlineExceeded)
		}
	}
}

// next returns the duration of the next ticker or deadline the runtime
// arms, which must be of kind: one collector's loop arms them in a fixed
// order, so anything else is the harness out of step with the runtime.
func (c *budgetClock) next(t *testing.T, kind budgetKind) time.Duration {
	t.Helper()
	select {
	case a := <-c.armed:
		if a.kind != kind {
			t.Fatalf("the runtime armed a %s (%s), want a %s", a.kind, a.d, kind)
		}
		return a.d
	case <-time.After(budgetHarnessGuard):
		t.Fatalf("the runtime never armed a %s within %s", kind, budgetHarnessGuard)
		return 0
	}
}

func (tick *budgetTick) C() <-chan time.Time { return tick.ch }
func (tick *budgetTick) Stop() {
	tick.clock.mu.Lock()
	tick.stopped = true
	tick.clock.mu.Unlock()
}

type budgetEvents struct{ calls chan string }

func (e *budgetEvents) CollectorError(string, error)                { e.calls <- "error" }
func (e *budgetEvents) CollectorDisabled(string, string, time.Time) { e.calls <- "disabled" }
func (e *budgetEvents) CollectorRecovered(string)                   { e.calls <- "recovered" }
func (e *budgetEvents) CollectorLateResult(string, error)           { e.calls <- "late" }

func (e *budgetEvents) wait(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-e.calls:
		if got != want {
			t.Fatalf("lifecycle call = %q, want %q", got, want)
		}
	case <-time.After(budgetHarnessGuard):
		t.Fatalf("no %q lifecycle call within %s", want, budgetHarnessGuard)
	}
}

func recv(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(budgetHarnessGuard):
		t.Fatalf("no %s within %s", what, budgetHarnessGuard)
	}
}

// budgetCollector stands in for a production collector on a host that never
// recovers: its first call ignores cancellation until released, every later
// call fails at once.
type budgetCollector struct {
	name        string
	release     chan struct{}
	returned    chan struct{}
	calls       atomic.Int32
	inFlight    atomic.Int32
	maxInFlight atomic.Int32
}

func (c *budgetCollector) Name() string                     { return c.name }
func (c *budgetCollector) Requires() []collector.Capability { return nil }
func (c *budgetCollector) Close() error                     { return nil }
func (c *budgetCollector) Init(context.Context, collector.Config, *collector.HostInfo) error {
	return nil
}

func (c *budgetCollector) Collect(context.Context, collector.Sink) error {
	n := c.inFlight.Add(1)
	for {
		max := c.maxInFlight.Load()
		if n <= max || c.maxInFlight.CompareAndSwap(max, n) {
			break
		}
	}
	defer func() {
		c.inFlight.Add(-1)
		c.returned <- struct{}{}
	}()
	if c.calls.Add(1) == 1 {
		<-c.release
		return nil
	}
	return errors.New("source unreadable on example-host")
}
