package alerting

import "time"

const (
	// IdleAlertTTL is how long a non-firing alert (inactive, pending or
	// resolved) is kept after its last evaluation; the sweep then removes it.
	// Firing alerts are never swept: they leave only by resolving, or, when
	// their (rule, host) bucket is full and a newcomer needs the slot, once
	// their rule's window (SetRuleWindow, else DefaultFiringTTL) has elapsed
	// without a further evaluation.
	IdleAlertTTL = 24 * time.Hour
	// DefaultFiringTTL is the staleness limit for firing alerts of a rule
	// that registered no window. Deliberately long: a firing alert that
	// nothing has evaluated for a week is stale by any rule type.
	DefaultFiringTTL = 7 * 24 * time.Hour
	// MaxAlertsPerBucket bounds the alerts tracked per (rule, host_id).
	// Label values come from agent-supplied attributes, so the key space is
	// untrusted; the budget is per source of cardinality so one host cannot
	// exhaust what other hosts or rules need. A full bucket evicts its own
	// inactive/resolved alerts, then stale pending ones, then firing ones past
	// their rule window (resolving them first); live pending and firing alerts
	// are never evicted, so a newcomer is dropped and counted instead.
	MaxAlertsPerBucket = 1000
	// MaxAlertHistory bounds one alert's recorded transitions (oldest dropped).
	MaxAlertHistory = 100

	// StalePendingAfter is how long a pending alert may go unevaluated
	// (hub clock) before a full bucket may evict it for a newcomer.
	StalePendingAfter = 15 * time.Minute

	sweepEvery        = 10 * time.Minute
	fullSweepCooldown = time.Minute
)
