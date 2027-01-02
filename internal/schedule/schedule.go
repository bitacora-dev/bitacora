// SPDX-License-Identifier: Apache-2.0

// Package schedule evaluates operator-declared scheduled jobs against the
// runs the hub knows about (ADR-0030). The evaluation is a pure function of
// the declarations, the known runs and a clock passed as a parameter: it
// persists no cursor and no derived state, so the answer is recomputed at
// read time and can be tested with an injected clock.
//
// DeadmanTracker (internal/alerting) is deliberately not reused here. It is
// a stateful, per-signal observer that treats a never-observed signal as
// "not overdue" and measures age from the last observation, whereas ADR-0030
// needs a stateless function, a "never run" state that counts as needing
// attention, and an age measured from last+every. The two share the same
// threshold (every+grace); when the alert engine evaluates job absences it
// should call Evaluate rather than keep a second copy of the cadence.
package schedule

import (
	"sort"
	"strconv"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// Declaration is one operator-declared job to watch (ADR-0030 section 1).
type Declaration struct {
	Job   string
	Every time.Duration
	Grace time.Duration
}

// State is where a job stands against its declaration.
type State string

const (
	// StateOnTime: a run is known and now <= last + every + grace.
	StateOnTime State = "on_time"
	// StateOverdue: a run is known and now > last + every + grace.
	StateOverdue State = "overdue"
	// StateNeverRun: declared, with no known run. It needs attention; it is
	// never presented as correct.
	StateNeverRun State = "never_run"
	// StateUndeclared: runs exist but nobody declared a schedule. Neither
	// punctuality nor lateness is claimed.
	StateUndeclared State = "undeclared"
	// StateRunning: the service a discovered timer triggers is activating or
	// active right now (ADR-0031); RunningSince says since when.
	StateRunning State = "running"
	// StateTimerInactive: the discovered timer is not active, is disabled or
	// masked, or the service it triggers is not in the inventory (ADR-0031).
	StateTimerInactive State = "timer_inactive"
)

// Evaluation is the result for one job. Last result is an independent axis:
// LastStatus says how the most recent run ended and never changes State.
// Failed systemd jobs sort ahead of non-overdue jobs.
type Evaluation struct {
	Job   string `json:"job"`
	State State  `json:"state"`
	// Source is SourceSystemd when a discovered timer triggers the job (even
	// if it is also declared) and SourceDeclared otherwise.
	Source string `json:"source"`
	// Schedule is the timer's calendar/monotonic expression, as text.
	Schedule       string     `json:"schedule,omitempty"`
	RunningSince   *time.Time `json:"running_since,omitempty"`
	LastFinishedAt *time.Time `json:"last_finished_at,omitempty"`
	// LastResult is the systemd Result of the service (e.g. "success").
	LastResult     string `json:"last_result,omitempty"`
	LastExitStatus *int   `json:"last_exit_status,omitempty"`
	// Visible says whether the summary shows the job by default. Declared
	// jobs are always visible; systemd-only jobs follow ADR-0031.
	Visible bool   `json:"visible"`
	Origin  string `json:"origin,omitempty"`
	// Stale marks systemd data older than the hub accepts as current.
	Stale bool `json:"stale,omitempty"`
	// EverySeconds and GraceSeconds echo the declaration; zero for an
	// undeclared job.
	EverySeconds int64 `json:"every_seconds,omitempty"`
	GraceSeconds int64 `json:"grace_seconds,omitempty"`
	// LastStartedAt is the started_at of the most recent known run of any
	// status; nil when no run is known.
	LastStartedAt *time.Time `json:"last_started_at,omitempty"`
	// LastStatus is the status of that run (it may be "running").
	LastStatus schema.JobStatus `json:"last_status,omitempty"`
	// LastTrigger is the trigger of that run, when the hub has the run; it
	// tells a run aborted from the Unraid plugin apart (ADR-0034).
	LastTrigger string `json:"last_trigger,omitempty"`
	// NextExpectedAt is last + every: an estimate from the declared cadence,
	// not a datum from any scheduler. Nil without a declaration or a run.
	NextExpectedAt *time.Time `json:"next_expected_at,omitempty"`
	// OverdueSeconds is the age of the absence, measured from last + every
	// (not from the end of the grace). Only set when State is overdue.
	OverdueSeconds int64 `json:"overdue_seconds,omitempty"`

	// The fields below are only set for the Unraid User Scripts source
	// (ADR-0034 section 3): the script's sanitised visible name and
	// description (display text, never interpreted), the schedule_kind
	// enumeration, and the flags of the closed list.
	Name                 string `json:"name,omitempty"`
	Description          string `json:"description,omitempty"`
	ScheduleKind         string `json:"schedule_kind,omitempty"`
	Unreadable           bool   `json:"unreadable,omitempty"`
	ScheduleUnreadable   bool   `json:"schedule_unreadable,omitempty"`
	RunningUnverified    bool   `json:"running_unverified,omitempty"`
	RequiresArrayStarted bool   `json:"requires_array_started,omitempty"`
	SkipsDuringParity    bool   `json:"skips_during_parity,omitempty"`
	ForegroundOnly       bool   `json:"foreground_only,omitempty"`
}

// Evaluate classifies every declared job and every undeclared job that has
// runs. The reference run of a job is the one with the greatest started_at
// among runs on this host with that job_name, whatever its status; callers
// pass runs for one host only. Results are ordered by what needs attention
// first: overdue (longest first), never run, on time (soonest expected
// first), then undeclared by name.
func Evaluate(declared []Declaration, runs []schema.Job, now time.Time) []Evaluation {
	latest := make(map[string]schema.Job, len(runs))
	for _, run := range runs {
		cur, ok := latest[run.JobName]
		if !ok || run.StartedAt.After(cur.StartedAt) || (run.StartedAt.Equal(cur.StartedAt) && run.ID > cur.ID) {
			latest[run.JobName] = run
		}
	}

	out := make([]Evaluation, 0, len(declared)+len(latest))
	seen := make(map[string]bool, len(declared))
	for _, d := range declared {
		if seen[d.Job] {
			continue
		}
		seen[d.Job] = true
		ev := Evaluation{
			Job:          d.Job,
			Source:       SourceDeclared,
			EverySeconds: int64(d.Every / time.Second),
			GraceSeconds: int64(d.Grace / time.Second),
		}
		run, ok := latest[d.Job]
		if !ok {
			ev.State = StateNeverRun
			out = append(out, ev)
			continue
		}
		last := run.StartedAt.UTC()
		next := last.Add(d.Every)
		ev.LastStartedAt = &last
		ev.LastStatus = run.Status
		ev.LastTrigger = run.Trigger
		ev.NextExpectedAt = &next
		if now.After(next.Add(d.Grace)) {
			ev.State = StateOverdue
			ev.OverdueSeconds = int64(now.Sub(next) / time.Second)
		} else {
			ev.State = StateOnTime
		}
		out = append(out, ev)
	}
	for name, run := range latest {
		if seen[name] {
			continue
		}
		last := run.StartedAt.UTC()
		out = append(out, Evaluation{Job: name, Source: SourceDeclared, State: StateUndeclared, LastStartedAt: &last, LastStatus: run.Status, LastTrigger: run.Trigger})
	}

	sortEvaluations(out)
	return out
}

// LastRunNeedsAttention reports whether the last run's result is a problem:
// failed, timed out or killed. A run whose result is unknown is not (it is
// not a success either), and a run aborted by hand from the Unraid plugin is
// killed but, by owner answer 8 of ADR-0034, not a problem. That exception
// needs the evaluation to come from the discovery source (the job is in the
// host's unraid_user_script snapshot): the trigger alone is set by the
// agent and is not authenticated, so it cannot hide a declared job's killed
// run. Whether the job is late is a separate axis, State.
func (e Evaluation) LastRunNeedsAttention() bool {
	switch e.LastStatus {
	case schema.JobFailed, schema.JobTimeout:
		return true
	case schema.JobKilled:
		return e.Source != SourceUnraidUserScripts || !schema.IsManualAbortFromDiscovery(e.LastStatus, e.LastTrigger)
	}
	return false
}

// Sort orders evaluations from several sources the way Evaluate orders its
// own, for callers that merge them.
func Sort(out []Evaluation) { sortEvaluations(out) }

// sortEvaluations orders evaluations by what needs attention first: overdue
// (longest first), never run, timer inactive, running, on time (soonest
// expected first), then undeclared, ties broken by name.
func sortEvaluations(out []Evaluation) {
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if evaluationRank(a) != evaluationRank(b) {
			return evaluationRank(a) < evaluationRank(b)
		}
		switch a.State {
		case StateOverdue:
			if a.OverdueSeconds != b.OverdueSeconds {
				return a.OverdueSeconds > b.OverdueSeconds
			}
		case StateOnTime:
			if a.NextExpectedAt != nil && b.NextExpectedAt != nil && !a.NextExpectedAt.Equal(*b.NextExpectedAt) {
				return a.NextExpectedAt.Before(*b.NextExpectedAt)
			}
			if (a.NextExpectedAt == nil) != (b.NextExpectedAt == nil) {
				return a.NextExpectedAt != nil
			}
		}
		return a.Job < b.Job
	})
}

func evaluationRank(e Evaluation) int {
	if e.Source == SourceSystemd && e.State != StateOverdue && e.LastStatus == schema.JobFailed {
		return 1
	}
	return rank(e.State)
}

func rank(s State) int {
	switch s {
	case StateOverdue:
		return 0
	case StateNeverRun:
		return 2
	case StateTimerInactive, StateNotEvaluated, StateEventTriggered:
		return 3
	case StateRunning:
		return 4
	case StateOnTime:
		return 5
	}
	return 6
}

// Inventory item attribute keys of a scheduled_job item. The item ID and
// Name are the job name. Durations travel as whole seconds (ADR-0030).
const (
	AttrEverySeconds = "every_seconds"
	AttrGraceSeconds = "grace_seconds"
)

// Item turns a declaration into its inventory item.
func (d Declaration) Item() schema.InventoryItem {
	return schema.InventoryItem{
		ID:   d.Job,
		Name: d.Job,
		Attrs: schema.Labels{
			AttrEverySeconds: strconv.FormatInt(int64(d.Every/time.Second), 10),
			AttrGraceSeconds: strconv.FormatInt(int64(d.Grace/time.Second), 10),
		},
	}
}

// FromInventory reads declarations back from a scheduled_job inventory.
// Items that do not parse into a positive cadence are skipped: the hub must
// not guess a cadence for a malformed item, and an absent row is reported
// elsewhere as "nothing declared".
func FromInventory(inv schema.Inventory) []Declaration {
	out := make([]Declaration, 0, len(inv.Items))
	for _, item := range inv.Items {
		every, err1 := strconv.ParseInt(item.Attrs[AttrEverySeconds], 10, 64)
		grace, err2 := strconv.ParseInt(item.Attrs[AttrGraceSeconds], 10, 64)
		if item.ID == "" || err1 != nil || err2 != nil || every <= 0 || grace < 0 {
			continue
		}
		out = append(out, Declaration{Job: item.ID, Every: time.Duration(every) * time.Second, Grace: time.Duration(grace) * time.Second})
	}
	return out
}
