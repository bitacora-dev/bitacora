package hubpipeline

import (
	"fmt"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func newTestRule(count int, window time.Duration) *eventRule {
	r := &eventRule{ID: "r", OnEvent: "x.y", Severity: "warn", GroupBy: []string{"subject.name"}}
	r.Threshold.Count = count
	r.Threshold.Window = duration(window)
	if err := r.validate(); err != nil {
		panic(err)
	}
	return r
}

func ev(host, subject string, ts time.Time) schema.Event {
	return schema.Event{HostID: host, TS: ts, Subject: schema.EventSubject{Name: subject}}
}

func observe(r *eventRule, e schema.Event, hub time.Time) int {
	return r.observe(e, r.labelsFor(e), hub)
}

func TestEventRule_ObservePrunesIdleKeysOnHubClock(t *testing.T) {
	r := newTestRule(3, time.Minute)
	hub := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 3000; i++ {
		observe(r, ev(fmt.Sprintf("h%d", i%50), fmt.Sprintf("s%d", i), hub), hub)
	}
	hub = hub.Add(time.Hour)
	observe(r, ev("h1", "fresh", hub.AddDate(-1, 0, 0)), hub) // far-past event time must not stall the sweep
	if n := r.occurrences.len(); n > 5 {
		t.Fatalf("idle keys were not pruned: %d remain", n)
	}
}

func TestEventRule_FloodingHostCannotStarveAnotherHostsWindow(t *testing.T) {
	r := newTestRule(3, time.Hour)
	hub := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	observe(r, ev("victim", "svc", hub), hub)
	observe(r, ev("victim", "svc", hub.Add(time.Second)), hub)
	for i := 0; i < maxOccurrenceKeysPerHost*3; i++ {
		observe(r, ev("noisy", fmt.Sprintf("s%d", i), hub), hub)
	}
	// Even a far-future event time from the noisy host must not touch the victim's window.
	observe(r, ev("noisy", "x", hub.Add(365*24*time.Hour)), hub)
	if got := observe(r, ev("victim", "svc", hub.Add(2*time.Second)), hub); got != 3 {
		t.Fatalf("victim's repeat count was reset or starved: got %d, want 3", got)
	}
	if r.occurrences.hostLen("noisy") > maxOccurrenceKeysPerHost {
		t.Fatalf("noisy host exceeded its key budget: %d", r.occurrences.hostLen("noisy"))
	}
	if r.occurrences.evictions == 0 {
		t.Fatal("saturation must be observable")
	}
}

func TestEventRule_SaturatedHostStillCountsNewKeys(t *testing.T) {
	r := newTestRule(2, time.Hour)
	hub := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < maxOccurrenceKeysPerHost*2; i++ {
		observe(r, ev("h", fmt.Sprintf("s%d", i), hub), hub)
	}
	// A new key on a saturated host is tracked (evicting the LRU), so a repeat reaches the threshold.
	observe(r, ev("h", "attack", hub), hub)
	if got := observe(r, ev("h", "attack", hub), hub); got != 2 {
		t.Fatalf("a saturated table must keep tracking new keys: got %d, want 2", got)
	}
}

func TestEventRule_PerKeyWindowIsCapped(t *testing.T) {
	r := newTestRule(1, time.Hour)
	hub := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < maxOccurrencesPerKey*2; i++ {
		observe(r, ev("h", "same", hub.Add(time.Duration(i)*time.Millisecond)), hub)
	}
	if n := r.occurrences.maxKeyLen(); n > maxOccurrencesPerKey {
		t.Fatalf("per-key window grew to %d", n)
	}
}
