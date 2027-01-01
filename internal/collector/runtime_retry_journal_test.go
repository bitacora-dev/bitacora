package collector

import (
	"context"
	"sync"
	"testing"
	"time"
)

// signallingReporter is the real EventReporter plus a channel announcing each
// lifecycle call, so a test knows when the runtime has reported a step.
type signallingReporter struct {
	*EventReporter
	calls chan string
	late  chan struct{}
}

func (s *signallingReporter) CollectorError(name string, err error) {
	s.EventReporter.CollectorError(name, err)
	s.calls <- "error"
}

func (s *signallingReporter) CollectorDisabled(name, reason string, retryAt time.Time) {
	s.EventReporter.CollectorDisabled(name, reason, retryAt)
	s.calls <- "disabled"
}

func (s *signallingReporter) CollectorRecovered(name string) {
	s.EventReporter.CollectorRecovered(name)
	s.calls <- "recovered"
}

func (s *signallingReporter) CollectorLateResult(name string, err error) {
	s.EventReporter.CollectorLateResult(name, err)
	s.late <- struct{}{}
}

func (s *signallingReporter) waitLate(t *testing.T) {
	t.Helper()
	select {
	case <-s.late:
	case <-time.After(harnessGuard):
		t.Fatal("runtime did not report the abandoned result")
	}
}

func (s *signallingReporter) wait(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-s.calls:
		if got != want {
			t.Fatalf("lifecycle call = %q, want %q", got, want)
		}
	case <-time.After(harnessGuard):
		t.Fatalf("no %q lifecycle call", want)
	}
}

// Forty-eight hours of a collector that never comes back: the journal and the
// event stream stay bounded to about one line an hour (ADR-0036).
func TestRetry_FortyEightHoursOfFailureKeepTheJournalBounded(t *testing.T) {
	for _, tc := range []struct {
		name              string
		random            float64
		retries, disabled int
	}{
		{"minimum jitter", 0, 56, 28}, {"no jitter", 0.5, 50, 48}, {"maximum jitter", 1, 46, 44},
	} {
		t.Run(tc.name, func(t *testing.T) { testFortyEightHoursOfFailure(t, tc.random, tc.retries, tc.disabled) })
	}
}

func testFortyEightHoursOfFailure(t *testing.T, random float64, wantRetries, wantDisabled int) {
	clock := newStepClock()
	sink := &eventSink{}
	log := &journal{}
	reporter := &signallingReporter{
		EventReporter: &EventReporter{Sink: sink, HostID: "host-quarry-01", Logf: log.Logf, Now: clock.Now},
		calls:         make(chan string, 4096),
		late:          make(chan struct{}, 4096),
	}
	c := newStepCollector("diskio", "block")
	rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: reporter, Rand: func() float64 { return random }}
	ctx, cancel := context.WithCancel(context.Background())
	rt.Start(ctx, []Registration{{Collector: c, Interval: retryInterval, Timeout: retryTimeout}})
	defer func() {
		cancel()
		rt.Close()
	}()
	clock.waitTicker(t)

	// Three hard timeouts on the 10 s schedule: the runtime disable.
	start := clock.Now()
	for i := 0; i < 3; i++ {
		clock.Advance(retryInterval - map[bool]time.Duration{true: 0, false: retryTimeout}[i == 0])
		clock.waitDeadline(t)
		clock.Advance(retryTimeout)
		reporter.wait(t, "error")
	}
	reporter.wait(t, "disabled")
	wait := clock.waitTicker(t)
	// The abandoned call finally returns; from now on every retry fails fast.
	c.release <- struct{}{}
	c.waitReturn(t)
	reporter.waitLate(t)
	if got := len(linesContaining(log.snapshot(), "returned after cancellation")); got != 1 {
		t.Fatalf("late result journal lines = %d, want 1", got)
	}

	retries := 0
	for clock.Now().Add(wait).Sub(start) <= 48*time.Hour {
		c.queue("error")
		clock.Advance(wait)
		clock.waitDeadline(t)
		c.waitReturn(t)
		reporter.wait(t, "disabled")
		wait = clock.waitTicker(t)
		retries++
	}

	// Disables at 0, 5, 15, 35 and 75 min, then every 60 min: 50 retries in
	// 48 h. Reported: the first disable, then one at 75 min and one every
	// hour after it — 48 events, never two within an hour.
	if retries != wantRetries {
		t.Fatalf("retries in 48 h = %d, want %d", retries, wantRetries)
	}
	disabled := eventsOfType(sink.snapshot(), DisabledEventType)
	if len(disabled) != wantDisabled {
		t.Fatalf("disabled events in 48 h = %d, want %d", len(disabled), wantDisabled)
	}
	for i := 1; i < len(disabled); i++ {
		if gap := disabled[i].TS.Sub(disabled[i-1].TS); gap < time.Hour {
			t.Fatalf("disabled events %d and %d are %s apart", i-1, i, gap)
		}
	}
	if got := len(sink.snapshot()); got != wantDisabled+1 {
		t.Fatalf("events in 48 h = %d, want %d", got, wantDisabled+1)
	}
	// One "timed out" line, one late-result line, 48 disable lines.
	if lines := log.snapshot(); len(lines) != wantDisabled+2 {
		t.Fatalf("journal lines in 48 h = %d, want %d: %q", len(lines), wantDisabled+2, lines)
	}
	if got := c.calls.Load(); got != int32(wantRetries+1) {
		t.Fatalf("collect calls = %d, want %d", got, wantRetries+1)
	}
}

// A collector that repeatedly recovers and immediately times out must report
// both state changes, while the cooldown bounds their steady-state rate.
func TestRetry_FlappingForFortyEightHours(t *testing.T) {
	clock := newStepClock()
	sink := &eventSink{}
	log := &journal{}
	var logMu sync.Mutex
	var logTimes []time.Time
	logf := func(format string, args ...any) {
		logMu.Lock()
		defer logMu.Unlock()
		logTimes = append(logTimes, clock.Now())
		log.Logf(format, args...)
	}
	reporter := &signallingReporter{EventReporter: &EventReporter{Sink: sink, HostID: "host-quarry-01", Logf: logf, Now: clock.Now}, calls: make(chan string, 4096), late: make(chan struct{}, 4096)}
	c := newStepCollector("diskio", "block")
	rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: reporter, Rand: func() float64 { return 0.5 }}
	ctx, cancel := context.WithCancel(context.Background())
	rt.Start(ctx, []Registration{{Collector: c, Interval: retryInterval, Timeout: retryTimeout}})
	defer func() { cancel(); rt.Close() }()
	clock.waitTicker(t)
	for i := 0; i < 3; i++ {
		if i == 0 {
			clock.Advance(retryInterval)
		} else {
			clock.Advance(retryInterval - retryTimeout)
		}
		clock.waitDeadline(t)
		clock.Advance(retryTimeout)
		reporter.wait(t, "error")
	}
	reporter.wait(t, "disabled")
	wait := clock.waitTicker(t)
	c.release <- struct{}{}
	c.waitReturn(t)
	reporter.waitLate(t)
	if got := len(linesContaining(log.snapshot(), "returned after cancellation")); got != 1 {
		t.Fatalf("late result journal lines = %d, want 1", got)
	}
	start := clock.Now()
	cycles := 0
	var steady time.Time
	for clock.Now().Add(wait+retryInterval+retryTimeout).Sub(start) <= 48*time.Hour {
		clock.Advance(wait)
		clock.waitDeadline(t)
		c.waitReturn(t)
		reporter.wait(t, "recovered")
		clock.waitTicker(t)
		c.queue("block")
		clock.Advance(retryInterval)
		clock.waitDeadline(t)
		clock.Advance(retryTimeout)
		reporter.wait(t, "disabled")
		wait = clock.waitTicker(t)
		c.release <- struct{}{}
		c.waitReturn(t)
		reporter.waitLate(t)
		cycles++
		if wait == time.Hour && steady.IsZero() {
			steady = clock.Now()
		}
	}
	events := sink.snapshot()
	disabled := eventsOfType(events, DisabledEventType)
	recovered := eventsOfType(events, RecoveredEventType)
	if len(disabled) != cycles+1 || len(recovered) != cycles {
		t.Fatalf("cycles=%d disabled=%d recovered=%d", cycles, len(disabled), len(recovered))
	}
	if cycles != 50 || len(log.snapshot()) != 103 {
		t.Fatalf("cycles=%d journal=%d, want 50 and 103 (101 state changes and two initial diagnostics)", cycles, len(log.snapshot()))
	}
	logMu.Lock()
	defer logMu.Unlock()
	for i, at := range logTimes {
		if at.Before(steady.Add(time.Hour)) {
			continue
		}
		count := 0
		for _, other := range logTimes[:i+1] {
			if other.After(at.Add(-time.Hour)) && !other.After(at) {
				count++
			}
		}
		if count > 2 {
			t.Fatalf("%d journal lines in rolling hour ending %s", count, at)
		}
	}
	for i, e := range events {
		if e.TS.Before(steady.Add(time.Hour)) || (e.Type != DisabledEventType && e.Type != RecoveredEventType) {
			continue
		}
		count := 0
		for _, other := range events[:i+1] {
			if (other.Type == DisabledEventType || other.Type == RecoveredEventType) && other.TS.After(e.TS.Add(-time.Hour)) && !other.TS.After(e.TS) {
				count++
			}
		}
		if count > 2 {
			t.Fatalf("%d lifecycle events in rolling hour ending %s", count, e.TS)
		}
	}
}
