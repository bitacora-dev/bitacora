package alerting

import (
	"fmt"
	"testing"
	"time"
)

func hostLabels(host, extra string) map[string]string {
	return map[string]string{"host_id": host, "unit": extra}
}

func TestManager_PrunesIdleResolvedAlertsOnHubClock(t *testing.T) {
	m := NewManager(nil)
	hub := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m.clock = func() time.Time { return hub }
	for i := 0; i < 2000; i++ {
		l := hostLabels(fmt.Sprintf("h%d", i), "u")
		m.Evaluate(hub, "r", l, "warn", true, 1, 0)
		m.Evaluate(hub, "r", l, "warn", false, 0, 0) // resolved
	}
	m.Evaluate(hub, "r", hostLabels("firing", "u"), "warn", true, 1, 0)

	hub = hub.Add(IdleAlertTTL + time.Hour)
	// An attacker-supplied far-past event time must not stall the sweep.
	m.Evaluate(hub.AddDate(-5, 0, 0), "r", hostLabels("new", "u"), "warn", false, 0, 0)

	if n := len(m.All()); n > 5 {
		t.Fatalf("idle resolved alerts were not pruned: %d remain", n)
	}
	if _, ok := m.Get("r", hostLabels("firing", "u")); !ok {
		t.Fatal("a firing alert must never be pruned by idleness")
	}
}

func TestManager_FullBucketOfFiringAlertsKeepsThemAndDropsNewOnes(t *testing.T) {
	m := NewManager(nil)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m.clock = func() time.Time { return now }

	victim, _ := m.Evaluate(now, "r", hostLabels("victim", "u"), "warn", true, 1, 0)
	notified := 0
	for i := 0; i < MaxAlertsPerBucket*3; i++ {
		if _, n := m.Evaluate(now, "r", hostLabels("noisy", fmt.Sprint(i)), "warn", true, 1, 0); n {
			notified++
		}
		m.Evaluate(now, "other", hostLabels("noisy", fmt.Sprint(i)), "warn", true, 1, 0)
	}
	if notified != MaxAlertsPerBucket {
		t.Fatalf("only tracked alerts may notify (no duplicates for untracked ones): %d", notified)
	}
	// Re-evaluating the same firing alerts must not re-notify: none was evicted.
	for i := 0; i < MaxAlertsPerBucket; i++ {
		if a, n := m.Evaluate(now, "r", hostLabels("noisy", fmt.Sprint(i)), "warn", true, 1, 0); n || a.State != StateFiring {
			t.Fatalf("firing alert %d was evicted or re-notified (state %s, notify %v)", i, a.State, n)
		}
	}
	if got, ok := m.Get("r", hostLabels("victim", "u")); !ok || got != victim || got.State != StateFiring {
		t.Fatal("another host's firing alert was disturbed")
	}
	count := map[string]int{}
	for _, a := range m.All() {
		if a.Labels["host_id"] == "noisy" {
			count[a.RuleID]++
		}
	}
	if count["r"] != MaxAlertsPerBucket || count["other"] != MaxAlertsPerBucket {
		t.Fatalf("each (rule, host) bucket is bounded and independent: %v", count)
	}
	if m.Dropped() == 0 {
		t.Fatal("saturation must be observable through Dropped()")
	}
}

func TestManager_EvictsIdleBeforeFiring(t *testing.T) {
	m := NewManager(nil)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m.clock = func() time.Time { return now }
	first := hostLabels("h", "firing-oldest")
	m.Evaluate(now, "r", first, "warn", true, 1, 0)
	for i := 0; i < MaxAlertsPerBucket-1; i++ {
		l := hostLabels("h", fmt.Sprint(i))
		m.Evaluate(now, "r", l, "warn", true, 1, 0)
		m.Evaluate(now, "r", l, "warn", false, 0, 0)
	}
	m.Evaluate(now, "r", hostLabels("h", "new"), "warn", true, 1, 0)
	if _, ok := m.Get("r", first); !ok {
		t.Fatal("a firing alert was evicted while idle ones were available")
	}
	if _, ok := m.Get("r", hostLabels("h", "new")); !ok {
		t.Fatal("the new alert must be tracked by evicting an idle one")
	}
	if m.Evictions() == 0 {
		t.Fatal("idle eviction must be counted")
	}
}

func TestAlert_HistoryIsBounded(t *testing.T) {
	a := NewAlert("fp", "r", nil, "warn")
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 10*MaxAlertHistory; i++ {
		a.Evaluate(now.Add(time.Duration(i)*time.Second), i%2 == 0, 1)
	}
	if len(a.History) > MaxAlertHistory {
		t.Fatalf("history grew to %d, cap is %d", len(a.History), MaxAlertHistory)
	}
}

// A flood of new label values in a (rule, host) bucket must not keep a real
// alert that is being evaluated from reaching firing.
func TestManager_PendingAlertReachesFiringWhileBucketIsFlooded(t *testing.T) {
	m := NewManager(nil)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	now := start
	m.clock = func() time.Time { return now }
	real := hostLabels("h", "real")
	forDur := 5 * time.Minute

	if a, _ := m.Evaluate(now, "r", real, "warn", true, 1, forDur); a.State != StatePending {
		t.Fatalf("setup: want pending, got %s", a.State)
	}
	flood := 0
	fired := false
	for cycle := 1; cycle <= 6 && !fired; cycle++ {
		now = start.Add(time.Duration(cycle) * time.Minute)
		for i := 0; i < MaxAlertsPerBucket*2; i++ { // many more new keys than the bucket holds
			flood++
			m.Evaluate(now, "r", hostLabels("h", fmt.Sprint("flood", flood)), "warn", true, 1, forDur)
		}
		a, notify := m.Evaluate(now, "r", real, "warn", true, 1, forDur)
		fired = notify && a.State == StateFiring
		if fired && cycle < 5 {
			t.Fatalf("fired early at cycle %d", cycle)
		}
	}
	if !fired {
		t.Fatal("the pending alert never reached firing: its pending start was lost to eviction")
	}
	if m.Dropped() == 0 {
		t.Fatal("the flood must be visible as dropped (untracked) new keys")
	}
}

func TestManager_StalePendingIsEvictedForNewcomersButLivePendingIsNot(t *testing.T) {
	m := NewManager(nil)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	m.clock = func() time.Time { return now }
	forDur := time.Hour
	live := hostLabels("h", "live")
	m.Evaluate(now, "r", live, "warn", true, 1, forDur)
	for i := 0; i < MaxAlertsPerBucket-1; i++ {
		m.Evaluate(now, "r", hostLabels("h", fmt.Sprint(i)), "warn", true, 1, forDur)
	}
	// Full of live pending alerts: a newcomer is not tracked.
	m.Evaluate(now, "r", hostLabels("h", "newcomer"), "warn", true, 1, forDur)
	if _, ok := m.Get("r", hostLabels("h", "newcomer")); ok {
		t.Fatal("a newcomer displaced a live pending alert")
	}
	// Later only `live` is still being evaluated; the one-shot fakes go stale.
	now = now.Add(StalePendingAfter + time.Minute)
	m.Evaluate(now, "r", live, "warn", true, 1, forDur)
	m.Evaluate(now, "r", hostLabels("h", "newcomer"), "warn", true, 1, forDur)
	if _, ok := m.Get("r", hostLabels("h", "newcomer")); !ok {
		t.Fatal("stale pending alerts must make room for newcomers")
	}
	a, ok := m.Get("r", live)
	if !ok || !a.PendingSince.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("the evaluated pending alert lost its pending start: %+v", a)
	}
}

// Firing alerts of an event-driven rule are only re-evaluated when a matching
// event arrives, so without an escape hatch a bucket of firing keys would mute
// the rule on that host until restart.
func fillFiring(m *Manager, now time.Time) {
	for i := 0; i < MaxAlertsPerBucket; i++ {
		m.Evaluate(now.Add(time.Duration(i)*time.Millisecond), "r", hostLabels("h", fmt.Sprint("old", i)), "warn", true, 1, 0)
	}
}

func TestManager_StaleFiringAlertIsResolvedAndEvictedForANewcomer(t *testing.T) {
	m := NewManager(nil)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hub := start
	m.clock = func() time.Time { return hub }
	m.SetRuleWindow("r", time.Hour)
	fillFiring(m, start)

	hub = start.Add(30 * 24 * time.Hour)
	a, notify := m.Evaluate(hub, "r", hostLabels("h", "real"), "warn", true, 1, 0)
	if !notify || a.State != StateFiring {
		t.Fatalf("a real new alert must be tracked and notified: notify=%v state=%s", notify, a.State)
	}
	resolved := m.TakeResolved()
	if len(resolved) != 1 || resolved[0].State != StateResolved || resolved[0].Labels["unit"] != "old0" {
		t.Fatalf("want exactly the stalest alert resolved once, got %+v", resolved)
	}
	if again := m.TakeResolved(); len(again) != 0 {
		t.Fatalf("resolve notifications must be delivered once, got %d more", len(again))
	}
	count := 0
	for _, x := range m.All() {
		if x.RuleID == "r" {
			count++
		}
	}
	if count != MaxAlertsPerBucket {
		t.Fatalf("bucket must stay bounded: %d", count)
	}
	// Re-evaluating the new alert does not notify again.
	if _, n := m.Evaluate(hub, "r", hostLabels("h", "real"), "warn", true, 1, 0); n {
		t.Fatal("duplicate notification for the new alert")
	}
}

func TestManager_FiringAlertInsideItsWindowIsNeverEvicted(t *testing.T) {
	m := NewManager(nil)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hub := start
	m.clock = func() time.Time { return hub }
	m.SetRuleWindow("r", time.Hour)
	fillFiring(m, start)

	hub = start.Add(30 * time.Minute)
	if _, n := m.Evaluate(hub, "r", hostLabels("h", "real"), "warn", true, 1, 0); n {
		t.Fatal("no room: the newcomer must be dropped, not notified")
	}
	if len(m.TakeResolved()) != 0 || m.Dropped() == 0 {
		t.Fatal("nothing may be resolved inside the window, and the drop must be counted")
	}
}

func TestManager_RuleWithoutWindowUsesTheDocumentedTTL(t *testing.T) {
	m := NewManager(nil)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hub := start
	m.clock = func() time.Time { return hub }
	fillFiring(m, start)
	hub = start.Add(DefaultFiringTTL - time.Hour)
	if _, n := m.Evaluate(hub, "r", hostLabels("h", "real"), "warn", true, 1, 0); n {
		t.Fatal("inside the default TTL nothing may be evicted")
	}
	hub = start.Add(DefaultFiringTTL + time.Hour)
	if _, n := m.Evaluate(hub, "r", hostLabels("h", "real"), "warn", true, 1, 0); !n {
		t.Fatal("past the default TTL the stalest firing alert is resolved and the newcomer tracked")
	}
}

func TestManager_ResolvedByEvictionRespectsSilences(t *testing.T) {
	silences := NewSilenceStore()
	m := NewManager(silences)
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	hub := start
	m.clock = func() time.Time { return hub }
	m.SetRuleWindow("r", time.Hour)
	fillFiring(m, start)
	sil, err := NewSilence(map[string]string{"unit": "old0"}, start.Add(-time.Hour), start.Add(60*24*time.Hour), "t", "c")
	if err != nil {
		t.Fatal(err)
	}
	silences.Add(sil)
	hub = start.Add(30 * 24 * time.Hour)
	m.Evaluate(hub, "r", hostLabels("h", "real"), "warn", true, 1, 0)
	if got := m.TakeResolved(); len(got) != 0 {
		t.Fatalf("a silenced alert's resolve must not notify: %+v", got)
	}
}
