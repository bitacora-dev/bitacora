package alerting

import (
	"container/list"
	"log/slog"
	"sync"
	"time"
)

// Manager owns every Alert, keyed by fingerprint (deduplication) and
// checks silences before deciding whether a fresh transition should
// notify.
//
// Memory is bounded per (rule, host_id) bucket: label values come from
// agent-supplied data, so each source gets its own budget
// (MaxAlertsPerBucket). A full bucket evicts its own inactive/resolved alerts
// (least recently used), then pending ones nobody has evaluated for
// StalePendingAfter. A firing alert is never
// evicted (that would re-notify it and lose its resolution): a bucket full
// of firing alerts does not track new ones, which neither notify nor
// deduplicate, are counted by Dropped() and logged. Idle alerts also expire
// after IdleAlertTTL. Expiry and sweeps use the hub's clock, never the timestamps
// carried by events.
type Manager struct {
	silences *SilenceStore
	clock    func() time.Time

	mu        sync.Mutex
	alerts    map[string]*entry
	buckets   map[bucketKey]*bucket
	lastSweep time.Time
	evictions uint64
	dropped   uint64
	windows   map[string]time.Duration
	resolved  []*Alert // resolved by eviction, awaiting TakeResolved
	lastWarn  time.Time
}

const (
	tierIdle = iota
	tierPending
	tierFiring
)

func tierOf(s State) int {
	switch s {
	case StateFiring:
		return tierFiring
	case StatePending:
		return tierPending
	}
	return tierIdle
}

type bucketKey struct{ rule, host string }

// bucket keeps two recency lists (front = most recent) so eviction is O(1):
// lists[tier] hold alerts by lifecycle tier (idle = inactive/resolved,
// pending, firing), each ordered by recency of evaluation (front = most
// recently evaluated; every Evaluate touches its entry).
type bucket struct {
	lists [3]*list.List
	n     int
}

type entry struct {
	alert   *Alert
	key     bucketKey
	fp      string
	el      *list.Element
	tier    int
	touched time.Time // hub clock
}

// NewManager returns a Manager. silences may be nil to disable silencing
// (nothing is ever suppressed).
func NewManager(silences *SilenceStore) *Manager {
	return &Manager{
		silences: silences,
		clock:    time.Now,
		alerts:   make(map[string]*entry),
		buckets:  make(map[bucketKey]*bucket),
	}
}

// Evictions reports how many alerts were evicted because their bucket was
// full. A non-zero, growing value means a rule/host is saturating its budget.
func (m *Manager) Evictions() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.evictions
}

// SetRuleWindow registers the window of an event-driven rule: a firing alert
// of that rule that no matching event has re-evaluated for a full window can
// no longer be firing (its condition would be false), so under saturation it
// may be resolved and evicted. Rules without a window use DefaultFiringTTL.
func (m *Manager) SetRuleWindow(ruleID string, window time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.windows == nil {
		m.windows = map[string]time.Duration{}
	}
	m.windows[ruleID] = window
}

// TakeResolved returns, once, the alerts that were resolved because a full
// bucket evicted them as stale. The caller delivers the normal "resolved"
// notification for each. Silenced alerts are not returned.
func (m *Manager) TakeResolved() []*Alert {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.resolved
	m.resolved = nil
	return out
}

// Dropped reports how many new alerts were not tracked because their bucket
// was full of firing alerts. A growing value means a rule/host is saturating
// its budget and some of its alerts are not being notified.
func (m *Manager) Dropped() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dropped
}

func (m *Manager) bucketFor(k bucketKey) *bucket {
	b := m.buckets[k]
	if b == nil {
		b = &bucket{lists: [3]*list.List{list.New(), list.New(), list.New()}}
		m.buckets[k] = b
	}
	return b
}

func (m *Manager) removeLocked(e *entry) {
	b := m.buckets[e.key]
	if b == nil {
		return
	}
	b.lists[e.tier].Remove(e.el)
	b.n--
	delete(m.alerts, e.fp)
	if b.n == 0 {
		delete(m.buckets, e.key)
	}
}

// sweepLocked drops inactive/resolved alerts idle for IdleAlertTTL on the hub
// clock. It runs at most once per sweepEvery, never per evaluation.
func (m *Manager) sweepLocked(hub time.Time) {
	m.lastSweep = hub
	for _, e := range m.alerts {
		if e.tier != tierFiring && hub.Sub(e.touched) >= IdleAlertTTL {
			m.removeLocked(e)
		}
	}
}

// Evaluate looks up (creating if needed) the alert identified by
// (ruleID, labels) and advances its state machine. It returns the alert
// and whether this evaluation should trigger a notification: a fresh
// firing or resolved transition that isn't currently silenced.
//
// A silenced transition still happens — state, history and dedup are all
// unaffected by silences, which only suppress the *notification*
// (ADR-0009 doesn't say silences should hide alerts from history, only
// from paging someone).
func (m *Manager) Evaluate(now time.Time, ruleID string, labels map[string]string, severity string, conditionTrue bool, value float64, forDuration time.Duration) (alert *Alert, shouldNotify bool) {
	fp := Fingerprint(ruleID, labels)
	hub := m.clock()

	m.mu.Lock()
	defer m.mu.Unlock()
	if hub.Sub(m.lastSweep) >= sweepEvery {
		m.sweepLocked(hub)
	}
	e, ok := m.alerts[fp]
	if !ok {
		key := bucketKey{rule: ruleID, host: labels["host_id"]}
		b := m.bucketFor(key)
		if b.n >= MaxAlertsPerBucket {
			// Eviction tiers: inactive/resolved (least recently used) first.
			// A pending alert is only evictable once nothing has evaluated it
			// for StalePendingAfter (hub clock): newcomers never displace an
			// alert that is being evaluated and counting down its `for`, so a
			// flood of new label values cannot reset or postpone it. Firing
			// alerts are never evicted.
			victim := b.lists[tierIdle].Back()
			if victim == nil {
				if p := b.lists[tierPending].Back(); p != nil && hub.Sub(p.Value.(*entry).touched) >= StalePendingAfter {
					victim = p
				}
			}
			if victim == nil {
				// Last resort: the stalest FIRING alert, but only once its
				// rule's window has fully elapsed with no matching event. It
				// is resolved (one normal resolved transition) before leaving.
				if f := b.lists[tierFiring].Back(); f != nil {
					fe := f.Value.(*entry)
					window, ok := m.windows[ruleID]
					if !ok {
						window = DefaultFiringTTL
					}
					if hub.Sub(fe.touched) >= window {
						if fe.alert.EvaluateFor(now, false, 0, 0) &&
							(m.silences == nil || !m.silences.Silenced(now, fe.alert.Labels)) {
							m.resolved = append(m.resolved, fe.alert)
						}
						victim = f
					}
				}
			}
			if victim == nil {
				// Only live pending/firing alerts: keep them, do not track this one.
				m.dropped++
				if hub.Sub(m.lastWarn) >= time.Minute {
					m.lastWarn = hub
					slog.Warn("alerting: alert budget saturated by live pending/firing alerts; new alert not tracked and not notified", "rule_id", ruleID, "host_id", key.host, "limit", MaxAlertsPerBucket, "dropped", m.dropped)
				}
				return NewAlert(fp, ruleID, labels, severity), false
			}
			m.removeLocked(victim.Value.(*entry))
			b = m.bucketFor(key)
			m.evictions++
			if hub.Sub(m.lastWarn) >= time.Minute {
				m.lastWarn = hub
				slog.Warn("alerting: alert budget saturated; evicting a non-firing alert", "rule_id", ruleID, "host_id", key.host, "limit", MaxAlertsPerBucket, "evictions", m.evictions)
			}
		}
		e = &entry{alert: NewAlert(fp, ruleID, labels, severity), key: key, fp: fp}
		e.el = b.lists[tierIdle].PushFront(e)
		b.n++
		m.alerts[fp] = e
	}
	a := e.alert

	transitioned := a.EvaluateFor(now, conditionTrue, value, forDuration)

	// Touch: hub-clock recency and the right list for the new state.
	e.touched = hub
	b := m.buckets[e.key]
	tier := tierOf(a.State)
	if e.tier == tier {
		b.lists[tier].MoveToFront(e.el)
	} else {
		b.lists[e.tier].Remove(e.el)
		e.tier = tier
		e.el = b.lists[tier].PushFront(e)
	}

	if !transitioned {
		return a, false
	}
	if m.silences != nil && m.silences.Silenced(now, labels) {
		return a, false
	}
	return a, true
}

// Get returns the alert for (ruleID, labels) if one has ever been
// evaluated, for status/UI lookups.
func (m *Manager) Get(ruleID string, labels map[string]string) (*Alert, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.alerts[Fingerprint(ruleID, labels)]
	if !ok {
		return nil, false
	}
	return e.alert, true
}

// Firing returns every alert currently in the firing state.
func (m *Manager) Firing() []*Alert {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []*Alert
	for _, e := range m.alerts {
		if e.alert.State == StateFiring {
			out = append(out, e.alert)
		}
	}
	return out
}

// All returns every alert the manager has ever evaluated, firing or not —
// for a full status listing.
func (m *Manager) All() []*Alert {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Alert, 0, len(m.alerts))
	for _, e := range m.alerts {
		out = append(out, e.alert)
	}
	return out
}
