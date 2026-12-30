package collector

import (
	"context"
	"testing"
	"time"
)

// signallingReporter is the real EventReporter plus a channel announcing each
// lifecycle call, so a test knows when the runtime has reported a step.
type signallingReporter struct {
	*EventReporter
	calls chan string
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

func (s *signallingReporter) wait(t *testing.T, want string) {
	t.Helper()
	select {
	case got := <-s.calls:
		if got != want {
			t.Fatalf("lifecycle call = %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("no %q lifecycle call", want)
	}
}

// Forty-eight hours of a collector that never comes back: the journal and the
// event stream stay bounded to about one line an hour (ADR-0036).
func TestRetry_FortyEightHoursOfFailureKeepTheJournalBounded(t *testing.T) {
	clock := newStepClock()
	sink := &eventSink{}
	log := &journal{}
	reporter := &signallingReporter{
		EventReporter: &EventReporter{Sink: sink, HostID: "host-quarry-01", Logf: log.Logf, Now: clock.Now},
		calls:         make(chan string, 4096),
	}
	c := newStepCollector("diskio", "block")
	rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: reporter, Rand: func() float64 { return 0.5 }}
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
	waitFor(t, func() bool { return len(linesContaining(log.snapshot(), "returned after cancellation")) == 1 })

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
	if retries != 50 {
		t.Fatalf("retries in 48 h = %d, want 50", retries)
	}
	disabled := eventsOfType(sink.snapshot(), DisabledEventType)
	if len(disabled) != 48 {
		t.Fatalf("disabled events in 48 h = %d, want 48", len(disabled))
	}
	for i := 1; i < len(disabled); i++ {
		if gap := disabled[i].TS.Sub(disabled[i-1].TS); gap < time.Hour {
			t.Fatalf("disabled events %d and %d are %s apart", i-1, i, gap)
		}
	}
	if got := len(sink.snapshot()); got != 49 {
		t.Fatalf("events in 48 h = %d, want 49 (one failing + 48 disabled)", got)
	}
	// One "timed out" line, one late-result line, 48 disable lines.
	if lines := log.snapshot(); len(lines) != 50 {
		t.Fatalf("journal lines in 48 h = %d, want 50: %q", len(lines), lines)
	}
	if got := c.calls.Load(); got != 51 {
		t.Fatalf("collect calls = %d, want 51 (the abandoned one and 50 retries)", got)
	}
}
