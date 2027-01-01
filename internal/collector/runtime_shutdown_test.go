package collector

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// A shutdown is not a collector failure. When the agent stops (SIGTERM,
// Close) while a Collect is running, the collector's context is cancelled
// through its parent; that must not be logged as a timeout, emitted as
// agent.collector_failing, counted towards the third-timeout disable, or
// logged later as a late result. Only the collector's own deadline counts.
//
// Every test runs in a testing/synctest bubble (see runtime_test.go): the
// sleeps that give a late result the chance to land wait for the runtime to
// settle, and a real deadline fires only once collectOnce waits on it.

func assertNothingReported(t *testing.T, sink *eventSink, log *journal) {
	t.Helper()
	if events := sink.snapshot(); len(events) != 0 {
		t.Fatalf("expected no events on shutdown, got %+v", events)
	}
	if lines := log.snapshot(); len(lines) != 0 {
		t.Fatalf("expected no journal lines on shutdown, got %q", lines)
	}
}

func TestRuntime_ParentCancelledMidCollectReportsNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		honours bool
	}{
		{name: "collector honours cancellation", honours: true},
		{name: "collector ignores cancellation", honours: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reporter, sink, log := newTestReporter(newManualClock())
				rt := &Runtime{Clock: &fakeClock{}, Sink: noopSink{}, Events: reporter}
				started := make(chan struct{})
				release := make(chan struct{})
				returned := make(chan struct{})
				c := &scriptedCollector{name: "cpu", collect: func(ctx context.Context) error {
					defer close(returned)
					close(started)
					if tc.honours {
						<-ctx.Done()
						return ctx.Err()
					}
					<-release
					return context.Canceled
				}}
				ctx, cancel := context.WithCancel(context.Background())
				reg := Registration{Collector: c, Interval: 10 * time.Second, Timeout: 8 * time.Second}
				var ticker Ticker = newFakeTicker()
				var state loopState

				stopped := make(chan bool, 1)
				go func() { stopped <- rt.collect(ctx, reg, &ticker, &state) }()
				<-started
				cancel()
				if !<-stopped {
					t.Fatal("expected the loop to stop once its parent context is cancelled")
				}
				close(release)
				<-returned
				// Give a late-result report, if any, the chance to land.
				time.Sleep(20 * time.Millisecond)

				if state.consecutiveTimeouts != 0 {
					t.Fatalf("consecutive timeouts = %d, want 0: a shutdown is not a timeout", state.consecutiveTimeouts)
				}
				assertNothingReported(t, sink, log)
			})
		})
	}
}

func TestRuntime_ParentCancelledWhileWaitingForAbandonedCallReportsNothingMore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reporter, sink, log := newTestReporter(newManualClock())
		rt := &Runtime{Clock: &fakeClock{}, Sink: noopSink{}, Events: reporter}
		release := make(chan struct{})
		returned := make(chan struct{})
		c := &scriptedCollector{name: "diskio", collect: func(context.Context) error {
			defer close(returned)
			<-release
			return context.DeadlineExceeded
		}}
		reg := Registration{Collector: c, Interval: time.Second, Timeout: 5 * time.Millisecond}
		var ticker Ticker = newFakeTicker()
		var state loopState
		// Both cycles run under the same loop context, as in runLoop.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		// A genuine timeout first: reported exactly once, counted once.
		if rt.collect(ctx, reg, &ticker, &state) {
			t.Fatal("one timeout must not disable the collector")
		}
		if state.consecutiveTimeouts != 1 {
			t.Fatalf("consecutive timeouts = %d, want 1 after a real timeout", state.consecutiveTimeouts)
		}
		eventsBefore, linesBefore := len(sink.snapshot()), len(log.snapshot())
		if eventsBefore != 1 || linesBefore != 1 {
			t.Fatalf("real timeout: events = %d, lines = %d, want 1 and 1", eventsBefore, linesBefore)
		}

		// The agent stops while the next cycle waits for the abandoned call.
		reg.Timeout = time.Minute
		stopped := make(chan bool, 1)
		go func() { stopped <- rt.collect(ctx, reg, &ticker, &state) }()
		time.Sleep(10 * time.Millisecond)
		cancel()
		if !<-stopped {
			t.Fatal("expected the loop to stop once its parent context is cancelled")
		}
		close(release)
		<-returned
		time.Sleep(20 * time.Millisecond)

		if state.consecutiveTimeouts != 1 {
			t.Fatalf("consecutive timeouts = %d, want still 1: a shutdown is not a timeout", state.consecutiveTimeouts)
		}
		if got := sink.snapshot(); len(got) != eventsBefore {
			t.Fatalf("events after shutdown = %+v, want only the earlier timeout", got)
		}
		if got := log.snapshot(); len(got) != linesBefore {
			t.Fatalf("journal after shutdown = %q, want only the earlier timeout line", got)
		}
	})
}

// The reviewer's reproduction, end to end: Close while a collector is in
// the middle of Collect.
func TestRuntime_CloseDuringCollectReportsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reporter, sink, log := newTestReporter(newManualClock())
		clock := &fakeClock{}
		started := make(chan struct{})
		c := &scriptedCollector{name: "cpu", collect: func(ctx context.Context) error {
			close(started)
			<-ctx.Done()
			return ctx.Err()
		}}
		rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: reporter}
		rt.Start(context.Background(), []Registration{{Collector: c, Interval: 10 * time.Second, Timeout: 8 * time.Second}})
		clock.tick()
		<-started
		rt.Close()
		time.Sleep(20 * time.Millisecond)

		assertNothingReported(t, sink, log)
	})
}

func TestRuntime_RealTimeoutStillReportsAndCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reporter, sink, log := newTestReporter(newManualClock())
		rt := &Runtime{Clock: &fakeClock{}, Sink: noopSink{}, Events: reporter}
		c := &scriptedCollector{name: "cpu", collect: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}}
		reg := Registration{Collector: c, Interval: time.Second, Timeout: time.Millisecond}
		var ticker Ticker = newFakeTicker()
		var state loopState

		if rt.collect(context.Background(), reg, &ticker, &state) {
			t.Fatal("one timeout must not disable the collector")
		}
		if state.consecutiveTimeouts != 1 {
			t.Fatalf("consecutive timeouts = %d, want 1", state.consecutiveTimeouts)
		}
		if got := len(eventsOfType(sink.snapshot(), FailingEventType)); got != 1 {
			t.Fatalf("failing events = %d, want 1", got)
		}
		if got := len(linesContaining(log.snapshot(), "timed out")); got != 1 {
			t.Fatalf("timeout journal lines = %d, want 1: %q", got, log.snapshot())
		}
	})
}
