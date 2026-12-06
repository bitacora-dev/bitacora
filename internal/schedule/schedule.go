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
	StateUndeclared    State = "undeclared"
	StateRunning       State = "running"
	StateTimerInactive State = "timer_inactive"
)

// Evaluation is the result for one job. Last result is an independent axis:
// LastStatus says how the most recent run ended and never changes State.
type Evaluation struct {
	Job            string     `json:"job"`
	State          State      `json:"state"`
	Source         string     `json:"source"`
	Schedule       string     `json:"schedule,omitempty"`
	RunningSince   *time.Time `json:"running_since,omitempty"`
	LastFinishedAt *time.Time `json:"last_finished_at,omitempty"`
	LastResult     string     `json:"last_result,omitempty"`
	Visible        bool       `json:"visible"`
	Origin         string     `json:"origin,omitempty"`
	Stale          bool       `json:"stale,omitempty"`
	// EverySeconds and GraceSeconds echo the declaration; zero for an
	// undeclared job.
	EverySeconds int64 `json:"every_seconds,omitempty"`
	GraceSeconds int64 `json:"grace_seconds,omitempty"`
	// LastStartedAt is the started_at of the most recent known run of any
	// status; nil when no run is known.
	LastStartedAt *time.Time `json:"last_started_at,omitempty"`
	// LastStatus is the status of that run (it may be "running").
	LastStatus schema.JobStatus `json:"last_status,omitempty"`
	// NextExpectedAt is last + every: an estimate from the declared cadence,
	// not a datum from any scheduler. Nil without a declaration or a run.
	NextExpectedAt *time.Time `json:"next_expected_at,omitempty"`
	// OverdueSeconds is the age of the absence, measured from last + every
	// (not from the end of the grace). Only set when State is overdue.
	OverdueSeconds int64 `json:"overdue_seconds,omitempty"`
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
			Source:       "declared",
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
		out = append(out, Evaluation{Job: name, Source: "declared", State: StateUndeclared, LastStartedAt: &last, LastStatus: run.Status})
	}

	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if rank(a.State) != rank(b.State) {
			return rank(a.State) < rank(b.State)
		}
		switch a.State {
		case StateOverdue:
			if a.OverdueSeconds != b.OverdueSeconds {
				return a.OverdueSeconds > b.OverdueSeconds
			}
		case StateOnTime:
			if !a.NextExpectedAt.Equal(*b.NextExpectedAt) {
				return a.NextExpectedAt.Before(*b.NextExpectedAt)
			}
		}
		return a.Job < b.Job
	})
	return out
}

func rank(s State) int {
	switch s {
	case StateOverdue:
		return 0
	case StateNeverRun:
		return 1
	case StateOnTime:
		return 2
	}
	return 3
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
