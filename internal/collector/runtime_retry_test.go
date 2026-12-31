package collector

import (
	"context"
	"errors"
	goruntime "runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// These tests cover the cool-down retry of a collector disabled at runtime
// (ADR-0036, amending ADR-0007 rule 2). Every instant comes from
// stepClock: the collection interval, the hard timeout of each Collect and
// the cool-down all fire only when the test advances the clock, so nothing
// here depends on wall-clock sleeps.

// harnessGuard bounds every wait on a runtime event. It never decides an
// outcome: the tests advance the fake clock only after the event they wait
// for (a ticker or deadline armed, a deadline released, an abandoned result
// published), so the guard only turns a runtime that never gets there into a
// failure with a message instead of a hang.
const harnessGuard = 30 * time.Second

// armedKind tells a ticker from a hard-timeout deadline in stepClock.armed.
type armedKind int

const (
	armedTicker armedKind = iota
	armedTimeout
)

type armed struct {
	kind     armedKind
	d        time.Duration
	finished <-chan struct{}
}

// stepClock is a Clock (and TimeoutClock) whose time only moves on Advance.
// Every ticker or deadline the runtime creates is announced on armed, which is
// how a test knows the runtime has reached the point it waits for before it
// moves time again.
type stepClock struct {
	mu           sync.Mutex
	now          time.Time
	tickers      []*stepTicker
	deadlines    []*stepDeadline
	armed        chan armed
	lastDeadline <-chan struct{}
}

func newStepClock() *stepClock {
	return &stepClock{
		now:   time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC),
		armed: make(chan armed, 4096),
	}
}

type stepTicker struct {
	clock   *stepClock
	ch      chan time.Time
	period  time.Duration
	next    time.Time
	stopped bool
}

func (t *stepTicker) C() <-chan time.Time { return t.ch }
func (t *stepTicker) Stop() {
	t.clock.mu.Lock()
	t.stopped = true
	t.clock.mu.Unlock()
}

type stepDeadline struct {
	at       time.Time
	cancel   context.CancelCauseFunc
	done     bool
	finished chan struct{}
}

func (c *stepClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *stepClock) NewTicker(d time.Duration) Ticker {
	c.mu.Lock()
	t := &stepTicker{clock: c, ch: make(chan time.Time, 1), period: d, next: c.now.Add(d)}
	c.tickers = append(c.tickers, t)
	c.mu.Unlock()
	c.armed <- armed{kind: armedTicker, d: d}
	return t
}

func (c *stepClock) WithTimeout(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	c.mu.Lock()
	dl := &stepDeadline{at: c.now.Add(d), cancel: cancel, finished: make(chan struct{})}
	c.deadlines = append(c.deadlines, dl)
	c.mu.Unlock()
	c.armed <- armed{kind: armedTimeout, d: d, finished: dl.finished}
	return ctx, func() {
		c.mu.Lock()
		dl.done = true
		c.mu.Unlock()
		cancel(context.Canceled)
		close(dl.finished)
	}
}

// Advance moves time forward and fires whatever fell due: each live ticker at
// most once (its channel holds one tick, like time.Ticker) and each pending
// deadline.
func (c *stepClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
	for _, t := range c.tickers {
		if t.stopped || t.next.After(c.now) {
			continue
		}
		select {
		case t.ch <- c.now:
		default:
		}
		for !t.next.After(c.now) {
			t.next = t.next.Add(t.period)
		}
	}
	for _, dl := range c.deadlines {
		if !dl.done && !dl.at.After(c.now) {
			dl.done = true
			dl.cancel(context.DeadlineExceeded)
		}
	}
}

// waitArmed returns the next ticker or deadline the runtime creates.
func (c *stepClock) waitArmed(t *testing.T) armed {
	t.Helper()
	select {
	case a := <-c.armed:
		return a
	case <-time.After(harnessGuard):
		t.Fatal("the runtime never armed a ticker or deadline")
		return armed{}
	}
}

// waitTicker skips deadlines and returns the period of the next ticker.
func (c *stepClock) waitTicker(t *testing.T) time.Duration {
	t.Helper()
	for {
		if a := c.waitArmed(t); a.kind == armedTicker {
			return a.d
		}
	}
}

// waitDeadline skips tickers and returns the next hard-timeout deadline.
func (c *stepClock) waitDeadline(t *testing.T) time.Duration {
	t.Helper()
	for {
		if a := c.waitArmed(t); a.kind == armedTimeout {
			c.lastDeadline = a.finished
			return a.d
		}
	}
}

// waitDeadlineFinished waits until collectOnce has released the deadline
// waitDeadline last returned, which it does only after choosing the cycle's
// outcome. Collect returning is not enough: the runtime has yet to receive
// its result, and advancing the clock past the deadline in between would
// make that cycle a timeout.
func (c *stepClock) waitDeadlineFinished(t *testing.T) {
	t.Helper()
	select {
	case <-c.lastDeadline:
	case <-time.After(harnessGuard):
		t.Fatal("runtime did not finish the collection deadline")
	}
}

type retryDisabled struct {
	reason  string
	retryAt time.Time
}

// retryEvents records lifecycle calls and announces each one on calls.
type retryEvents struct {
	mu        sync.Mutex
	errors    int
	disabled  []retryDisabled
	recovered int
	calls     chan string
	late      chan struct{}
}

func newRetryEvents() *retryEvents {
	return &retryEvents{calls: make(chan string, 4096), late: make(chan struct{}, 4096)}
}

func (e *retryEvents) CollectorError(string, error) {
	e.mu.Lock()
	e.errors++
	e.mu.Unlock()
	e.calls <- "error"
}

func (e *retryEvents) CollectorDisabled(_ string, reason string, retryAt time.Time) {
	e.mu.Lock()
	e.disabled = append(e.disabled, retryDisabled{reason: reason, retryAt: retryAt})
	e.mu.Unlock()
	e.calls <- "disabled"
}

func (e *retryEvents) CollectorRecovered(string) {
	e.mu.Lock()
	e.recovered++
	e.mu.Unlock()
	e.calls <- "recovered"
}

// CollectorLateResult is called after the runtime publishes the abandoned result.
func (e *retryEvents) CollectorLateResult(string, error) { e.late <- struct{}{} }

func (e *retryEvents) waitLate(t *testing.T) {
	t.Helper()
	select {
	case <-e.late:
	case <-time.After(harnessGuard):
		t.Fatal("runtime did not report the abandoned result")
	}
}

func (e *retryEvents) wait(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-e.calls:
		if got != want {
			t.Fatalf("lifecycle call = %q, want %q", got, want)
		}
	case <-time.After(harnessGuard):
		t.Fatalf("no %q lifecycle call", want)
	}
}

func (e *retryEvents) lastDisabled(t *testing.T) retryDisabled {
	t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.disabled) == 0 {
		t.Fatal("no disable recorded")
	}
	return e.disabled[len(e.disabled)-1]
}

func (e *retryEvents) snapshot() (errs, disabled, recovered int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.errors, len(e.disabled), e.recovered
}

// stepCollector does, on each call, what the test queued for it. A call
// with nothing queued succeeds. "block" ignores its context until the test
// releases it, which is exactly the misbehaving collector rule 2 contains.
type stepCollector struct {
	name    string
	mu      sync.Mutex
	steps   []string
	release chan struct{}
	started chan string
	returns chan struct{}
	calls   atomic.Int32
}

func newStepCollector(name string, steps ...string) *stepCollector {
	return &stepCollector{
		name:    name,
		steps:   steps,
		release: make(chan struct{}),
		started: make(chan string, 1024),
		returns: make(chan struct{}, 1024),
	}
}

func (c *stepCollector) queue(steps ...string) {
	c.mu.Lock()
	c.steps = append(c.steps, steps...)
	c.mu.Unlock()
}

func (c *stepCollector) Name() string                                  { return c.name }
func (c *stepCollector) Requires() []Capability                        { return nil }
func (c *stepCollector) Init(context.Context, Config, *HostInfo) error { return nil }
func (c *stepCollector) Close() error                                  { return nil }

func (c *stepCollector) Collect(ctx context.Context, _ Sink) error {
	c.calls.Add(1)
	c.mu.Lock()
	step := "ok"
	if len(c.steps) > 0 {
		step = c.steps[0]
		c.steps = c.steps[1:]
	}
	c.mu.Unlock()
	c.started <- step
	defer func() { c.returns <- struct{}{} }()
	switch step {
	case "block":
		<-c.release
		return nil
	case "honour":
		<-ctx.Done()
		return ctx.Err()
	case "error":
		return errors.New("device read failed on example-disk")
	default:
		return nil
	}
}

func (c *stepCollector) waitReturn(t *testing.T) {
	t.Helper()
	select {
	case <-c.returns:
	case <-time.After(harnessGuard):
		t.Fatal("collector call never returned")
	}
}

// drainStarted drops the started entries of earlier calls. Call it only when
// every earlier call has started, as the harness does once each has returned
// or is blocked on release.
func (c *stepCollector) drainStarted() {
	for {
		select {
		case <-c.started:
		default:
			return
		}
	}
}

func (c *stepCollector) waitStarted(t *testing.T) string {
	t.Helper()
	select {
	case s := <-c.started:
		return s
	case <-time.After(harnessGuard):
		t.Fatal("collector call never started")
		return ""
	}
}

const (
	retryInterval = 10 * time.Second
	retryTimeout  = 8 * time.Second
)

type retryHarness struct {
	t      *testing.T
	clock  *stepClock
	events *retryEvents
	c      *stepCollector
	rt     *Runtime
	cancel context.CancelFunc
	// sinceTick is how far the clock moved since the collector's current
	// ticker last fired (or was created), so the next tick is reached
	// exactly and never fires twice inside one test step.
	sinceTick time.Duration
}

// tick moves the clock to the collector's next scheduled cycle.
func (h *retryHarness) tick() {
	h.clock.Advance(retryInterval - h.sinceTick)
	h.sinceTick = 0
}

// expire lets the hard timeout of the running cycle pass.
func (h *retryHarness) expire() {
	h.clock.Advance(retryTimeout)
	h.sinceTick += retryTimeout
}

// recovered waits for the retry's recovery and the fresh schedule it starts.
func (h *retryHarness) recovered() {
	h.t.Helper()
	h.events.wait(h.t, "recovered")
	if got := h.clock.waitTicker(h.t); got != retryInterval {
		h.t.Fatalf("schedule after recovery = %s, want the normal %s", got, retryInterval)
	}
	h.sinceTick = 0
}

// startRetryHarness starts a runtime with one collector on the 10 s class
// and a jitter source that always lands on the middle (no jitter).
func startRetryHarness(t *testing.T, c *stepCollector) *retryHarness {
	t.Helper()
	h := &retryHarness{t: t, clock: newStepClock(), events: newRetryEvents(), c: c}
	h.rt = &Runtime{Clock: h.clock, Sink: noopSink{}, Events: h.events, Rand: func() float64 { return 0.5 }}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	h.rt.Start(ctx, []Registration{{Collector: c, Interval: retryInterval, Timeout: retryTimeout}})
	if got := h.clock.waitTicker(t); got != retryInterval {
		t.Fatalf("first ticker = %s, want %s", got, retryInterval)
	}
	t.Cleanup(func() {
		h.cancel()
		h.rt.Close()
		close(c.release)
	})
	return h
}

// timeoutCycle fires one scheduled cycle and lets its hard timeout expire.
// A cycle that starts a new Collect (wantStep is its queued step) lets the
// deadline pass only once that call is running: collectOnce arms the deadline
// before the call's goroutine runs, so expiring at once could leave the call
// not yet started when the test counts it. A cycle that only waits for an
// abandoned call (wantStep empty) starts nothing.
func (h *retryHarness) timeoutCycle(wantStep string) {
	h.t.Helper()
	if wantStep != "" {
		h.c.drainStarted()
	}
	h.tick()
	if got := h.clock.waitDeadline(h.t); got != retryTimeout {
		h.t.Fatalf("hard timeout = %s, want %s (ADR-0007: interval × 0.8)", got, retryTimeout)
	}
	if wantStep != "" {
		if step := h.c.waitStarted(h.t); step != wantStep {
			h.t.Fatalf("timed-out call step = %q, want %q", step, wantStep)
		}
	}
	h.expire()
	h.events.wait(h.t, "error")
}

// cleanCycle fires one scheduled cycle that the collector completes.
func (h *retryHarness) cleanCycle() {
	h.t.Helper()
	before := h.c.calls.Load()
	h.tick()
	h.clock.waitDeadline(h.t)
	h.c.waitReturn(h.t)
	h.clock.waitDeadlineFinished(h.t)
	if h.c.calls.Load() != before+1 {
		h.t.Fatalf("collect calls = %d, want %d", h.c.calls.Load(), before+1)
	}
}

// disableByTimeouts reaches the runtime disable through ADR-0007 rule 2: one
// call that never returns, then two cycles that wait for it in vain.
func (h *retryHarness) disableByTimeouts() time.Duration {
	h.t.Helper()
	h.timeoutCycle("block")
	h.timeoutCycle("")
	h.timeoutCycle("")
	h.events.wait(h.t, "disabled")
	return h.clock.waitTicker(h.t)
}

// releaseAbandoned lets the call abandoned at its deadline finish and waits
// until the runtime has published its result. Collect returning is not
// enough: until the result is published, a cool-down that ends counts the
// call as still running and skips the retry, arming no deadline.
func (h *retryHarness) releaseAbandoned() {
	h.t.Helper()
	h.c.release <- struct{}{}
	h.c.waitReturn(h.t)
	h.events.waitLate(h.t)
}

// retry advances through a cool-down of wait and lets the retry's Collect
// start.
func (h *retryHarness) retry(wait time.Duration) {
	h.t.Helper()
	h.clock.Advance(wait)
}

func TestRetry_DisabledCollectorComesBackAfterFiveMinutes(t *testing.T) {
	c := newStepCollector("cpu", "block")
	h := startRetryHarness(t, c)

	wait := h.disableByTimeouts()
	if wait != 5*time.Minute {
		t.Fatalf("first cool-down = %s, want 5m", wait)
	}
	disabledAt := h.clock.Now()
	if got := h.events.lastDisabled(t).retryAt; !got.Equal(disabledAt.Add(5 * time.Minute)) {
		t.Fatalf("reported next retry = %s, want %s", got, disabledAt.Add(5*time.Minute))
	}
	h.releaseAbandoned()

	// One second short of the cool-down nothing runs; the retry fires at 5 min.
	h.clock.Advance(5*time.Minute - time.Second)
	h.clock.Advance(time.Second)
	h.clock.waitDeadline(t)
	c.waitReturn(t)
	h.recovered()

	for i := 0; i < 5; i++ {
		h.cleanCycle()
	}
	if _, disabled, recovered := h.events.snapshot(); disabled != 1 || recovered != 1 {
		t.Fatalf("disabled=%d recovered=%d, want 1 and 1", disabled, recovered)
	}
}

func TestRetry_FailedRetriesDoubleTheWaitUpToOneHour(t *testing.T) {
	c := newStepCollector("diskio", "block")
	h := startRetryHarness(t, c)

	wait := h.disableByTimeouts()
	h.releaseAbandoned()
	want := []time.Duration{10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour, time.Hour}
	for i, next := range want {
		c.queue("error")
		h.retry(wait)
		h.clock.waitDeadline(t)
		c.waitReturn(t)
		h.events.wait(t, "disabled")
		wait = h.clock.waitTicker(t)
		if wait != next {
			t.Fatalf("wait after failed retry %d = %s, want %s", i+1, wait, next)
		}
		got := h.events.lastDisabled(t)
		if !got.retryAt.Equal(h.clock.Now().Add(next)) {
			t.Fatalf("reported next retry = %s, want now+%s", got.retryAt, next)
		}
		if !strings.Contains(got.reason, "retry failed") {
			t.Fatalf("reason = %q, want it to say the retry failed", got.reason)
		}
	}
	if _, _, recovered := h.events.snapshot(); recovered != 0 {
		t.Fatalf("recovered = %d, want 0", recovered)
	}
}

func TestRetry_TimeoutOnProbationKeepsTheDoubledWait(t *testing.T) {
	c := newStepCollector("cpu", "block")
	h := startRetryHarness(t, c)

	wait := h.disableByTimeouts()
	h.releaseAbandoned()
	h.retry(wait)
	h.clock.waitDeadline(t)
	c.waitReturn(t)
	h.recovered()

	// Probation cycle 1 is clean; cycle 2 times out once and that is enough.
	h.cleanCycle()
	c.queue("block")
	h.tick()
	h.clock.waitDeadline(t)
	h.expire()
	h.events.wait(t, "disabled")
	if wait = h.clock.waitTicker(t); wait != 10*time.Minute {
		t.Fatalf("cool-down after a probation timeout = %s, want the doubled 10m", wait)
	}
	if !strings.Contains(h.events.lastDisabled(t).reason, "probation") {
		t.Fatalf("reason = %q, want it to mention probation", h.events.lastDisabled(t).reason)
	}

	// Recover again and finish probation with three clean cycles: the next
	// disable starts from 5 minutes again.
	h.releaseAbandoned()
	h.retry(wait)
	h.clock.waitDeadline(t)
	c.waitReturn(t)
	h.recovered()
	for i := 0; i < 3; i++ {
		h.cleanCycle()
	}
	c.queue("block")
	if wait = h.disableByTimeouts(); wait != 5*time.Minute {
		t.Fatalf("cool-down after a completed probation = %s, want 5m", wait)
	}
}

func TestRetry_SkippedWhileTheAbandonedCollectIsStillRunning(t *testing.T) {
	c := newStepCollector("cpu", "block")
	h := startRetryHarness(t, c)

	wait := h.disableByTimeouts()
	// The call abandoned three cycles ago is still blocked: the retry must
	// not start a second Collect next to it.
	h.retry(wait)
	h.events.wait(t, "disabled")
	if wait = h.clock.waitTicker(t); wait != 10*time.Minute {
		t.Fatalf("wait after a skipped retry = %s, want 10m", wait)
	}
	if got := c.calls.Load(); got != 1 {
		t.Fatalf("collect calls = %d, want only the abandoned one", got)
	}
	if !strings.Contains(h.events.lastDisabled(t).reason, "still running") {
		t.Fatalf("reason = %q, want it to say the previous call is still running", h.events.lastDisabled(t).reason)
	}

	h.releaseAbandoned()
	h.retry(wait)
	h.clock.waitDeadline(t)
	c.waitReturn(t)
	h.events.wait(t, "recovered")
}

func TestRetry_StartupDisabledCollectorIsNeverRetried(t *testing.T) {
	failingInit := &initFailingCollector{stepCollector: newStepCollector("smart")}
	missingCap := &capCollector{stepCollector: newStepCollector("docker")}
	reg := Registry{}
	reg.Register(failingInit, retryInterval, retryTimeout)
	reg.Register(missingCap, retryInterval, retryTimeout)
	regs, disabled := reg.Resolve(context.Background(), Config{}, &HostInfo{}, map[Capability]bool{})
	if len(regs) != 0 || len(disabled) != 2 {
		t.Fatalf("resolve = %d registrations, %d disabled; want 0 and 2", len(regs), len(disabled))
	}

	clock := newStepClock()
	events := newRetryEvents()
	rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: events, Rand: func() float64 { return 0.5 }}
	rt.Start(context.Background(), regs)
	for i := 0; i < 48; i++ {
		clock.Advance(time.Hour)
	}
	rt.Close()
	if failingInit.calls.Load() != 0 || missingCap.calls.Load() != 0 {
		t.Fatalf("start-up disabled collectors ran: %d and %d calls", failingInit.calls.Load(), missingCap.calls.Load())
	}
	if errs, d, r := events.snapshot(); errs+d+r != 0 {
		t.Fatalf("lifecycle calls = %d/%d/%d, want none", errs, d, r)
	}
}

type initFailingCollector struct{ *stepCollector }

func (c *initFailingCollector) Init(context.Context, Config, *HostInfo) error {
	return errors.New("no such device")
}

type capCollector struct{ *stepCollector }

func (c *capCollector) Requires() []Capability { return []Capability{"docker.socket"} }

func TestRetry_ShutdownDuringTheCoolDownReportsNothing(t *testing.T) {
	c := newStepCollector("cpu", "block")
	h := startRetryHarness(t, c)
	h.disableByTimeouts()
	h.releaseAbandoned()

	errs, disabled, recovered := h.events.snapshot()
	h.cancel()
	h.rt.Close()
	if e, d, r := h.events.snapshot(); e != errs || d != disabled || r != recovered {
		t.Fatalf("lifecycle after shutdown = %d/%d/%d, want %d/%d/%d", e, d, r, errs, disabled, recovered)
	}
}

func TestRetry_ShutdownDuringTheRetryReportsNothing(t *testing.T) {
	c := newStepCollector("cpu", "block")
	h := startRetryHarness(t, c)
	wait := h.disableByTimeouts()
	h.releaseAbandoned()

	c.queue("honour")
	h.retry(wait)
	// disableByTimeouts already took the started entry of the abandoned
	// "block" call, so the next one is the retry's.
	if step := c.waitStarted(t); step != "honour" {
		t.Fatalf("retry step = %q, want honour", step)
	}
	errs, disabled, recovered := h.events.snapshot()
	h.cancel()
	c.waitReturn(t)
	h.rt.Close()
	if e, d, r := h.events.snapshot(); e != errs || d != disabled || r != recovered {
		t.Fatalf("lifecycle after shutdown = %d/%d/%d, want %d/%d/%d", e, d, r, errs, disabled, recovered)
	}
}

func TestRetry_JitterStaysWithinTenPercent(t *testing.T) {
	for _, tc := range []struct {
		r    float64
		want time.Duration
	}{
		{0, 4*time.Minute + 30*time.Second},
		{0.5, 5 * time.Minute},
		{0.999999999, 5*time.Minute + 30*time.Second},
	} {
		rt := &Runtime{Rand: func() float64 { return tc.r }}
		got := rt.jitter(5 * time.Minute)
		if diff := got - tc.want; diff < -time.Millisecond || diff > time.Millisecond {
			t.Fatalf("jitter(5m) with r=%v = %s, want %s", tc.r, got, tc.want)
		}
	}
	rt := &Runtime{}
	for i := 0; i < 1000; i++ {
		if got := rt.jitter(time.Hour); got < 54*time.Minute || got > 66*time.Minute {
			t.Fatalf("default jitter(1h) = %s, outside ±10%%", got)
		}
	}
}

func TestRetry_RequestCollectionDuringTheCoolDownIsDropped(t *testing.T) {
	c := newStepCollector("cpu", "block")
	h := startRetryHarness(t, c)
	wait := h.disableByTimeouts()
	h.releaseAbandoned()

	h.rt.RequestCollection("cpu")
	h.rt.RequestCollection("cpu")
	h.retry(wait)
	h.clock.waitDeadline(t)
	c.waitReturn(t)
	h.recovered()
	// One clean scheduled cycle: had the requests been kept, a second call
	// would have started here.
	h.cleanCycle()
	if got := c.calls.Load(); got != 3 {
		t.Fatalf("collect calls = %d, want 3 (abandoned, retry, one cycle)", got)
	}
}

func TestRetry_NoGoroutineLeak(t *testing.T) {
	before := goruntime.NumGoroutine()
	c := newStepCollector("cpu", "block")
	clock := newStepClock()
	events := newRetryEvents()
	rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: events, Rand: func() float64 { return 0.5 }}
	h := &retryHarness{t: t, clock: clock, events: events, c: c, rt: rt}
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	rt.Start(ctx, []Registration{{Collector: c, Interval: retryInterval, Timeout: retryTimeout}})
	clock.waitTicker(t)

	wait := h.disableByTimeouts()
	h.releaseAbandoned()
	h.retry(wait)
	clock.waitDeadline(t)
	c.waitReturn(t)
	h.recovered()
	h.cleanCycle()

	cancel()
	rt.Close()
	deadline := time.Now().Add(5 * time.Second)
	for goruntime.NumGoroutine() > before && time.Now().Before(deadline) {
		goruntime.Gosched()
	}
	if after := goruntime.NumGoroutine(); after > before {
		t.Fatalf("goroutines: %d before, %d after Close", before, after)
	}
}
