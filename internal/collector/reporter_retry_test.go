package collector

import (
	"strings"
	"testing"
	"time"
)

// Reporter side of the cool-down retry (ADR-0036): a runtime disable says
// when the next retry is, repeated disables of a collector that keeps failing
// are rate-limited to one an hour, and a recovery after a retry is reported
// once and clears the disabled state.

func TestEventReporter_RuntimeDisableSaysWhenTheRetryIs(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)
	retryAt := clock.Now().Add(5 * time.Minute)

	r.CollectorDisabled("cpu", "exceeded its 8s timeout 3 times in a row", retryAt)

	disabled := eventsOfType(sink.snapshot(), DisabledEventType)
	if len(disabled) != 1 {
		t.Fatalf("disabled events = %d, want 1", len(disabled))
	}
	e := disabled[0]
	if got := e.Attrs["next_retry"]; got != retryAt.UTC().Format(time.RFC3339) {
		t.Fatalf("next_retry = %q, want %q", got, retryAt.UTC().Format(time.RFC3339))
	}
	if e.Attrs["stage"] != DisabledStageRuntime {
		t.Fatalf("stage = %q, want runtime", e.Attrs["stage"])
	}
	if !strings.Contains(e.Title, "retried") || !strings.Contains(e.Title, "restart") {
		t.Fatalf("title %q should say it will be retried and that a restart still works", e.Title)
	}
	lines := log.snapshot()
	if len(lines) != 1 || !strings.Contains(lines[0], "next retry around "+retryAt.UTC().Format(time.RFC3339)) {
		t.Fatalf("journal = %q, want one line with the next retry", lines)
	}
}

func TestEventReporter_RepeatedDisablesAreAtMostOneAnHour(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)

	// The disable instants of a collector whose retries all fail, without
	// jitter: 0, then 5, 10, 20, 40 and 60 minutes of cool-down after each.
	waits := []time.Duration{5 * time.Minute, 10 * time.Minute, 20 * time.Minute, 40 * time.Minute, time.Hour, time.Hour, time.Hour}
	for _, wait := range waits {
		r.CollectorDisabled("diskio", "retry failed", clock.Now().Add(wait))
		clock.Advance(wait)
	}
	// Disables at 0, 5, 15, 35, 75, 135 and 195 min: reported at 0, 75, 135, 195.
	disabled := eventsOfType(sink.snapshot(), DisabledEventType)
	if len(disabled) != 4 {
		t.Fatalf("disabled events = %d, want 4", len(disabled))
	}
	for i := 1; i < len(disabled); i++ {
		if gap := disabled[i].TS.Sub(disabled[i-1].TS); gap < time.Hour {
			t.Fatalf("disabled events %d and %d are %s apart, want at least an hour", i-1, i, gap)
		}
	}
	if got := len(log.snapshot()); got != 4 {
		t.Fatalf("journal lines = %d, want 4: %q", got, log.snapshot())
	}
}

func TestEventReporter_RecoveryAfterARetryIsReportedOnce(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)

	r.CollectorError("cpu", &TimeoutError{Timeout: 8 * time.Second})
	r.CollectorDisabled("cpu", "exceeded its 8s timeout 3 times in a row", clock.Now().Add(5*time.Minute))
	clock.Advance(5 * time.Minute)
	r.CollectorRecovered("cpu")
	r.CollectorRecovered("cpu")

	recovered := eventsOfType(sink.snapshot(), RecoveredEventType)
	if len(recovered) != 1 {
		t.Fatalf("recovered events = %d, want 1", len(recovered))
	}
	if recovered[0].Attrs["collector"] != "cpu" || recovered[0].Attrs["retried"] != "true" {
		t.Fatalf("recovered attrs = %+v, want collector=cpu retried=true", recovered[0].Attrs)
	}
	if got := linesContaining(log.snapshot(), "recovered"); len(got) != 1 {
		t.Fatalf("recovery lines = %q, want 1", got)
	}

	// Back to normal: a new failure is a new state change and is reported.
	r.CollectorError("cpu", &TimeoutError{Timeout: 8 * time.Second})
	if got := len(eventsOfType(sink.snapshot(), FailingEventType)); got != 2 {
		t.Fatalf("failing events = %d, want 2 (one per streak)", got)
	}
}

func TestEventReporter_DisableAfterARecoveryIsAlwaysReported(t *testing.T) {
	clock := newManualClock()
	r, sink, _ := newTestReporter(clock)

	r.CollectorDisabled("cpu", "exceeded its 8s timeout 3 times in a row", clock.Now().Add(5*time.Minute))
	clock.Advance(5 * time.Minute)
	r.CollectorRecovered("cpu")
	clock.Advance(20 * time.Second)
	// Inside the hour, but the hub was told the collector is back: the new
	// stop must reach it or the panel would show a reading that is not there.
	r.CollectorDisabled("cpu", "exceeded its 8s timeout during probation after a retry", clock.Now().Add(10*time.Minute))

	if got := len(eventsOfType(sink.snapshot(), DisabledEventType)); got != 2 {
		t.Fatalf("disabled events = %d, want 2", got)
	}
}

func TestEventReporter_FailureLimitIsPerCollector(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)
	names := []string{"cpu", "diskio", "memory"}
	for i := 0; i < 48*6; i++ {
		for _, name := range names {
			r.CollectorDisabled(name, "retry failed", clock.Now().Add(10*time.Minute))
		}
		clock.Advance(10 * time.Minute)
	}
	events := eventsOfType(sink.snapshot(), DisabledEventType)
	if len(events) != 48*len(names) || len(log.snapshot()) != 48*len(names) {
		t.Fatalf("events=%d lines=%d, want %d each", len(events), len(log.snapshot()), 48*len(names))
	}
	counts := map[string]int{}
	for _, e := range events {
		counts[e.Attrs["collector"]]++
	}
	for _, name := range names {
		if counts[name] != 48 {
			t.Errorf("%s: %d events, want 48", name, counts[name])
		}
	}
}
