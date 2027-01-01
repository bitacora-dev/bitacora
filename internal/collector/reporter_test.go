package collector

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// manualClock is a fake wall clock for the reporter: tests move it forward
// explicitly to cover an hour of failures in microseconds.
type manualClock struct {
	mu  sync.Mutex
	now time.Time
}

func newManualClock() *manualClock {
	return &manualClock{now: time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)}
}

func (c *manualClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *manualClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// journal records every line the reporter writes, as the agent's logger
// would write it to stderr (and systemd to the journal).
type journal struct {
	mu    sync.Mutex
	lines []string
}

func (j *journal) Logf(format string, args ...any) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.lines = append(j.lines, fmt.Sprintf(format, args...))
}

func (j *journal) snapshot() []string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return append([]string(nil), j.lines...)
}

// eventSink records only events; it is safe for the runtime's goroutines.
type eventSink struct {
	noopSink
	mu     sync.Mutex
	events []Event
}

func (s *eventSink) Event(e Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *eventSink) snapshot() []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Event(nil), s.events...)
}

func eventsOfType(events []Event, eventType string) []Event {
	var out []Event
	for _, e := range events {
		if e.Type == eventType {
			out = append(out, e)
		}
	}
	return out
}

func linesContaining(lines []string, fragment string) []string {
	var out []string
	for _, line := range lines {
		if strings.Contains(line, fragment) {
			out = append(out, line)
		}
	}
	return out
}

func newTestReporter(clock *manualClock) (*EventReporter, *eventSink, *journal) {
	sink := &eventSink{}
	log := &journal{}
	return &EventReporter{
		Sink:   sink,
		HostID: "host-quarry-01",
		Logf:   log.Logf,
		Now:    clock.Now,
	}, sink, log
}

func TestEventReporter_ImplementsEvents(t *testing.T) {
	var _ Events = &EventReporter{}
}

func TestEventReporter_FirstErrorIsReportedOnceAsFailing(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)

	r.CollectorError("cpu", errors.New("reading /proc/stat: device busy"))

	events := sink.snapshot()
	if len(events) != 1 {
		t.Fatalf("events = %d, want 1: %+v", len(events), events)
	}
	e := events[0]
	if e.Type != FailingEventType {
		t.Fatalf("type = %q, want %q", e.Type, FailingEventType)
	}
	if e.Severity != schema.SeverityWarn {
		t.Errorf("severity = %q, want warn", e.Severity)
	}
	if e.HostID != "host-quarry-01" || e.Source != "agent" || e.ID == "" || !e.TS.Equal(clock.Now()) {
		t.Errorf("event identity not filled: %+v", e)
	}
	if err := e.Validate(); err != nil {
		t.Errorf("event does not validate: %v", err)
	}
	for key, want := range map[string]string{
		"collector":   "cpu",
		"kind":        "error",
		"consecutive": "1",
		"reminder":    "false",
	} {
		if got := e.Attrs[key]; got != want {
			t.Errorf("attrs[%s] = %q, want %q", key, got, want)
		}
	}
	if !strings.Contains(e.Attrs["reason"], "device busy") {
		t.Errorf("reason = %q, want the collector's error", e.Attrs["reason"])
	}

	lines := log.snapshot()
	if len(lines) != 1 {
		t.Fatalf("journal lines = %d, want 1: %q", len(lines), lines)
	}
	for _, want := range []string{`"cpu"`, "device busy", "consecutive failures: 1"} {
		if !strings.Contains(lines[0], want) {
			t.Errorf("journal line %q lacks %q", lines[0], want)
		}
	}
}

func TestEventReporter_TimeoutIsReportedWithItsOwnKind(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)

	r.CollectorError("diskio", &TimeoutError{Timeout: 5 * time.Second})

	events := sink.snapshot()
	if len(events) != 1 || events[0].Attrs["kind"] != "timeout" {
		t.Fatalf("events = %+v, want one failing event of kind timeout", events)
	}
	if !strings.Contains(events[0].Attrs["reason"], "5s") {
		t.Errorf("reason = %q, want the timeout value", events[0].Attrs["reason"])
	}
	if lines := log.snapshot(); len(lines) != 1 || !strings.Contains(lines[0], "timed out") {
		t.Fatalf("journal = %q, want one line saying it timed out", lines)
	}
}

func TestEventReporter_ErrorThenRecoveryIsReportedOnceEach(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)

	for i := 0; i < 5; i++ {
		r.CollectorError("memory", errors.New("meminfo unreadable"))
		clock.Advance(20 * time.Second)
	}
	r.CollectorRecovered("memory")
	// A second recovery for the same streak (or one without any failure)
	// is not a state change and says nothing.
	r.CollectorRecovered("memory")
	r.CollectorRecovered("network")

	events := sink.snapshot()
	if got := len(eventsOfType(events, FailingEventType)); got != 1 {
		t.Errorf("failing events = %d, want 1", got)
	}
	recovered := eventsOfType(events, RecoveredEventType)
	if len(recovered) != 1 {
		t.Fatalf("recovered events = %d, want 1: %+v", len(recovered), events)
	}
	if recovered[0].Severity != schema.SeverityInfo {
		t.Errorf("recovered severity = %q, want info", recovered[0].Severity)
	}
	if recovered[0].Attrs["collector"] != "memory" || recovered[0].Attrs["failures"] != "5" {
		t.Errorf("recovered attrs = %+v, want collector=memory failures=5", recovered[0].Attrs)
	}
	if len(events) != 2 {
		t.Errorf("events = %d, want 2 (failing + recovered)", len(events))
	}

	lines := log.snapshot()
	if len(lines) != 2 {
		t.Fatalf("journal lines = %d, want 2: %q", len(lines), lines)
	}
	if !strings.Contains(lines[1], "recovered") || !strings.Contains(lines[1], "5 failures") {
		t.Errorf("recovery line = %q", lines[1])
	}
}

func TestEventReporter_RuntimeDisableIsWarnAndDistinctFromMissingCapability(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)

	r.CollectorError("cpu", &TimeoutError{Timeout: 5 * time.Second})
	r.CollectorError("cpu", &TimeoutError{Timeout: 5 * time.Second})
	r.CollectorError("cpu", &TimeoutError{Timeout: 5 * time.Second})
	r.CollectorDisabled("cpu", "exceeded its 5s timeout 3 times in a row", clock.Now().Add(5*time.Minute))
	for _, e := range eventsOfType(sink.snapshot(), DisabledEventType) {
		if e.Fingerprint != FailingEventType+":cpu" {
			t.Errorf("disabled fingerprint = %q", e.Fingerprint)
		}
	}

	disabled := eventsOfType(sink.snapshot(), DisabledEventType)
	if len(disabled) != 1 {
		t.Fatalf("disabled events = %d, want 1", len(disabled))
	}
	e := disabled[0]
	if e.Severity != schema.SeverityWarn {
		t.Errorf("severity = %q, want warn", e.Severity)
	}
	if e.Attrs["stage"] != DisabledStageRuntime {
		t.Errorf("stage = %q, want %q", e.Attrs["stage"], DisabledStageRuntime)
	}
	if e.Attrs["collector"] != "cpu" || !strings.Contains(e.Attrs["reason"], "3 times") {
		t.Errorf("attrs = %+v", e.Attrs)
	}
	if !strings.Contains(e.Title, "restart") {
		t.Errorf("title %q should tell how to bring it back", e.Title)
	}

	disabledLines := linesContaining(log.snapshot(), "disabled")
	if len(disabledLines) != 1 {
		t.Fatalf("disabled journal lines = %d, want 1: %q", len(disabledLines), log.snapshot())
	}

	// Anything the dead loop could still report afterwards stays quiet.
	r.CollectorDisabled("cpu", "exceeded its 5s timeout 3 times in a row", clock.Now().Add(5*time.Minute))
	r.CollectorError("cpu", &TimeoutError{Timeout: 5 * time.Second})
	if got := len(eventsOfType(sink.snapshot(), DisabledEventType)); got != 1 {
		t.Errorf("disabled events after repeats = %d, want 1", got)
	}
}

func TestEmitDisabledEvents_MarksTheStartupStage(t *testing.T) {
	sink := &recordingSink{}
	EmitDisabledEvents(sink, "host-quarry-01", []Disabled{{Name: "smart", Reason: `missing capability "storage.smart"`}}, time.Now())
	if got := sink.events[0].Attrs["stage"]; got != DisabledStageStartup {
		t.Fatalf("stage = %q, want %q", got, DisabledStageStartup)
	}
}

func TestEventReporter_RateLimitsACollectorFailingEveryCycleForAnHour(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)

	// One failure every 10 s for an hour and a half of fake time: 541 calls.
	for elapsed := time.Duration(0); elapsed <= 90*time.Minute; elapsed += 10 * time.Second {
		r.CollectorError("cpu", errors.New("reading /proc/stat: device busy"))
		clock.Advance(10 * time.Second)
	}

	failing := eventsOfType(sink.snapshot(), FailingEventType)
	// The state change at 0 and exactly one reminder at the hour.
	if len(failing) != 2 {
		t.Fatalf("failing events over 90 min = %d, want 2 (start + one hourly reminder)", len(failing))
	}
	if failing[0].Attrs["reminder"] != "false" || failing[1].Attrs["reminder"] != "true" {
		t.Errorf("reminder flags = %q, %q", failing[0].Attrs["reminder"], failing[1].Attrs["reminder"])
	}
	if gap := failing[1].TS.Sub(failing[0].TS); gap < time.Hour {
		t.Errorf("reminder came after %s, want at least an hour", gap)
	}
	if failing[1].Attrs["consecutive"] != "361" {
		t.Errorf("reminder consecutive = %q, want 361", failing[1].Attrs["consecutive"])
	}
	if failing[0].Fingerprint == "" || failing[0].Fingerprint != failing[1].Fingerprint {
		t.Errorf("start and reminder should share a fingerprint: %q vs %q", failing[0].Fingerprint, failing[1].Fingerprint)
	}
	if lines := log.snapshot(); len(lines) != 2 {
		t.Fatalf("journal lines over 90 min = %d, want 2: %q", len(lines), lines)
	}
}

func TestEventReporter_ChangingFailureKindIsAStateChange(t *testing.T) {
	clock := newManualClock()
	r, sink, _ := newTestReporter(clock)

	r.CollectorError("cpu", errors.New("boom"))
	r.CollectorError("cpu", errors.New("boom"))
	r.CollectorError("cpu", &TimeoutError{Timeout: 5 * time.Second})
	r.CollectorError("cpu", &TimeoutError{Timeout: 5 * time.Second})

	failing := eventsOfType(sink.snapshot(), FailingEventType)
	if len(failing) != 2 || failing[0].Attrs["kind"] != "error" || failing[1].Attrs["kind"] != "timeout" {
		t.Fatalf("failing events = %+v, want error then timeout", failing)
	}
}

func TestEventReporter_NilSinkAndNilLoggerDoNotPanic(t *testing.T) {
	r := &EventReporter{}
	r.CollectorError("cpu", errors.New("boom"))
	r.CollectorError("cpu", &TimeoutError{Timeout: time.Second})
	r.CollectorRecovered("cpu")
	r.CollectorDisabled("cpu", "exceeded its 1s timeout 3 times in a row", time.Time{})
	r.CollectorError("cpu", nil)

	var nilReporter *EventReporter
	nilReporter.CollectorError("cpu", errors.New("boom"))
	nilReporter.CollectorDisabled("cpu", "x", time.Time{})
	nilReporter.CollectorRecovered("cpu")
}

func TestEventReporter_ScrubsUserPathsAndSecretsFromReasons(t *testing.T) {
	clock := newManualClock()
	r, sink, log := newTestReporter(clock)

	r.CollectorError("shareusage", errors.New(`walking /home/mira.okafor/media: permission denied; GET http://svc:hunter2@proxy.invalid:2375/v1?token=abc123 failed; Authorization: Bearer xyz789`))

	e := sink.snapshot()[0]
	line := log.snapshot()[0]
	for _, leaked := range []string{"mira.okafor", "hunter2", "abc123", "xyz789"} {
		if strings.Contains(e.Attrs["reason"], leaked) || strings.Contains(e.Title, leaked) {
			t.Errorf("event leaks %q: %q / %q", leaked, e.Title, e.Attrs["reason"])
		}
		if strings.Contains(line, leaked) {
			t.Errorf("journal leaks %q: %q", leaked, line)
		}
	}
	if !strings.Contains(e.Attrs["reason"], "permission denied") {
		t.Errorf("scrubbing removed the useful part: %q", e.Attrs["reason"])
	}

	r.CollectorError("hwmon", errors.New(strings.Repeat("x", 4096)))
	long := eventsOfType(sink.snapshot(), FailingEventType)[1]
	if n := len(long.Attrs["reason"]); n > maxReasonBytes+len("…") {
		t.Errorf("reason length = %d, want it capped near %d", n, maxReasonBytes)
	}
}

// TestRuntimeWithReporter_ThreeTimeoutsDisableWithOneLineAndOneEvent drives
// the real runtime with the injected clock. Collect respects its context
// but always needs longer than the hard timeout, which is how a loaded host
// makes cpu or diskio miss their deadline (see TestRuntime_SlowSink...).
// It runs in a testing/synctest bubble (see runtime_test.go).
func TestRuntimeWithReporter_ThreeTimeoutsDisableWithOneLineAndOneEvent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := &fakeClock{}
		wall := newManualClock()
		r, sink, log := newTestReporter(wall)

		c := &scriptedCollector{
			name: "cpu",
			collect: func(ctx context.Context) error {
				<-ctx.Done()
				// Returns only after the deadline, the way a Collect stuck in a
				// slow write does even when it honours cancellation.
				time.Sleep(5 * time.Millisecond)
				return ctx.Err()
			},
		}
		rt := &Runtime{Clock: clock, Sink: noopSink{}, Events: r}
		rt.Start(context.Background(), []Registration{{Collector: c, Interval: 50 * time.Millisecond, Timeout: 10 * time.Millisecond}})
		defer rt.Close()

		for i := 0; i < 3; i++ {
			clock.tick()
			waitFor(t, func() bool { return len(eventsOfType(sink.snapshot(), FailingEventType)) >= 1 })
			time.Sleep(30 * time.Millisecond)
			wall.Advance(10 * time.Second)
		}
		waitFor(t, func() bool { return len(eventsOfType(sink.snapshot(), DisabledEventType)) == 1 })

		// More ticks after the disable must not run or report anything else.
		clock.tick()
		time.Sleep(30 * time.Millisecond)

		events := sink.snapshot()
		if got := len(eventsOfType(events, DisabledEventType)); got != 1 {
			t.Fatalf("disabled events = %d, want exactly 1", got)
		}
		if got := len(eventsOfType(events, FailingEventType)); got != 1 {
			t.Fatalf("failing (timeout) events = %d, want exactly 1 for the streak", got)
		}
		lines := log.snapshot()
		if got := len(linesContaining(lines, "disabled")); got != 1 {
			t.Fatalf("disabled journal lines = %d, want exactly 1: %q", got, lines)
		}
		if len(linesContaining(lines, "timed out")) != 1 || len(linesContaining(lines, "next retry")) != 1 {
			t.Fatalf("expected one timeout and one disable line: %q", lines)
		}
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached within 2s")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestRuntime_TimeoutRecoveryStartsNewFailure runs four cycles — timeout,
// timeout, clean, timeout — on a real 1 ms deadline inside a testing/synctest
// bubble, so the deadline fires only once collectOnce waits on it and the
// abandoned call is always back before the next cycle's deadline.
func TestRuntime_TimeoutRecoveryStartsNewFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clock := newManualClock()
		reporter, sink, _ := newTestReporter(clock)
		rt := &Runtime{Clock: &fakeClock{}, Sink: noopSink{}, Events: reporter}
		calls := 0
		c := &scriptedCollector{name: "cpu", collect: func(ctx context.Context) error {
			calls++
			if calls != 3 {
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}}
		reg := Registration{Collector: c, Interval: time.Second, Timeout: time.Millisecond}
		var ticker Ticker = newFakeTicker()
		var state loopState
		for i := 0; i < 4; i++ {
			rt.collect(context.Background(), reg, &ticker, &state)
		}
		events := sink.snapshot()
		if got := len(eventsOfType(events, FailingEventType)); got != 2 {
			t.Errorf("failing events = %d, want 2", got)
		}
		if got := len(eventsOfType(events, RecoveredEventType)); got != 1 {
			t.Errorf("recovered events = %d, want 1", got)
		}
	})
}

// CollectorLateResult writes one journal line for the first late result of
// an abandoned call, scrubbed like any other reason, and never an event: the
// timeout was already reported when the call was abandoned.
func TestEventReporter_LateResultIsOneJournalLineAndNoEvent(t *testing.T) {
	r, sink, log := newTestReporter(newManualClock())

	r.CollectorLateResult("diskio", errors.New("read /home/quarry-ops/secret.txt: permission denied"))
	r.CollectorLateResult("diskio", errors.New("again"))
	r.CollectorLateResult("cpu", nil)

	if events := sink.snapshot(); len(events) != 0 {
		t.Fatalf("expected no events for late results, got %+v", events)
	}
	lines := log.snapshot()
	if len(lines) != 2 {
		t.Fatalf("expected one line per collector, got %q", lines)
	}
	if !strings.Contains(lines[0], `collector "diskio" returned after cancellation: `) || strings.Contains(lines[0], "quarry-ops") {
		t.Fatalf("diskio late line not scrubbed or malformed: %q", lines[0])
	}
	if lines[1] != `collector "cpu" returned after cancellation` {
		t.Fatalf("cpu late line = %q", lines[1])
	}

	var nilReporter *EventReporter
	nilReporter.CollectorLateResult("cpu", nil)
}
