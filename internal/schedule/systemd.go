package schedule

import (
	"strconv"
	"strings"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// TimerLateMargin allows for collection and transport delays (the default
// collector interval is 30 seconds) without delaying a missed run for long.
const TimerLateMargin = 2 * time.Minute

// Evaluation sources.
const (
	SourceSystemd  = "systemd"
	SourceDeclared = "declared"
)

func instant(v string) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}

// nextElapse rejects unset and implausible systemd timer timestamps.
func nextElapse(value string) *time.Time {
	t := instant(value)
	if t == nil || t.Before(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)) {
		return nil
	}
	return t
}

// TimerJob returns the job name a timer triggers (its service unit without
// ".service"), or false when the timer does not trigger a service.
func TimerJob(timer schema.InventoryItem) (string, bool) {
	unit := timer.Attrs["unit"]
	if !strings.HasSuffix(unit, ".service") {
		return "", false
	}
	return strings.TrimSuffix(unit, ".service"), true
}

// EvaluateSystemd merges discovered timers (ADR-0031) with declared jobs
// (ADR-0030). A job only present in systemd is evaluated from the timer and
// its service. A job both declared and discovered is reported once, with
// source systemd, but the declaration is never lost: its cadence and grace
// are kept, and a run older than last + every + grace is still overdue even
// when the timer claims otherwise. systemd data only enriches it (schedule
// text, next elapse, running state, last result, a start time the service
// knows about but no Job reported). Declared-only jobs are evaluated exactly
// as Evaluate does. The result is sorted once, after merging.
func EvaluateSystemd(declared []Declaration, runs []schema.Job, timers, services []schema.InventoryItem, now time.Time) []Evaluation {
	base := Evaluate(declared, runs, now)
	declaredByName := make(map[string]Declaration, len(declared))
	for _, d := range declared {
		if _, ok := declaredByName[d.Job]; !ok {
			declaredByName[d.Job] = d
		}
	}
	serviceByName := make(map[string]schema.InventoryItem, len(services))
	for _, s := range services {
		serviceByName[s.ID] = s
	}
	latest := map[string]schema.Job{}
	for _, r := range runs {
		if v, ok := latest[r.JobName]; !ok || r.StartedAt.After(v.StartedAt) || (r.StartedAt.Equal(v.StartedAt) && r.ID > v.ID) {
			latest[r.JobName] = r
		}
	}
	result := make(map[string]Evaluation, len(base)+len(timers))
	for _, e := range base {
		result[e.Job] = e
	}
	for _, timer := range timers {
		name, ok := TimerJob(timer)
		if !ok {
			continue
		}
		svc, found := serviceByName[timer.Attrs["unit"]]
		ev := evaluateTimer(name, timer, svc, found, latest, now)
		if d, ok := declaredByName[name]; ok {
			anchor := ev.LastStartedAt
			if run, exists := latest[name]; exists {
				if !failedWithoutStart(ev) {
					ev.LastStatus = run.Status
				}
				if anchor == nil {
					t := run.StartedAt.UTC()
					anchor = &t
				}
			}
			ev = mergeDeclared(ev, d, anchor, now)
		}
		result[name] = ev
	}
	out := make([]Evaluation, 0, len(result))
	for _, e := range result {
		out = append(out, e)
	}
	sortEvaluations(out)
	return out
}

func evaluateTimer(name string, timer, svc schema.InventoryItem, found bool, latest map[string]schema.Job, now time.Time) Evaluation {
	ev := Evaluation{
		Job:            name,
		Source:         SourceSystemd,
		Origin:         timer.Attrs["origin"],
		Schedule:       strings.TrimSpace(timer.Attrs["calendar"] + " " + timer.Attrs["monotonic"]),
		NextExpectedAt: nextElapse(timer.Attrs["next_elapse"]),
		LastStartedAt:  instant(svc.Attrs["exec_main_start"]),
		LastFinishedAt: instant(svc.Attrs["exec_main_exit"]),
		LastResult:     svc.Attrs["result"],
	}
	if status, err := strconv.Atoi(svc.Attrs["exec_main_status"]); err == nil {
		ev.LastExitStatus = &status
	}
	switch ev.LastResult {
	case "":
	case "success":
		// systemd reports success for a unit that never ran, so success only
		// counts once a start is known.
		if ev.LastStartedAt != nil {
			ev.LastStatus = schema.JobSuccess
		}
	default:
		// Any other result is a failure, even without a start time: an
		// activation can fail before a process exists (start-limit-hit,
		// resources), and systemd resets Result on every start, so it always
		// describes the latest activation.
		ev.LastStatus = schema.JobFailed
	}
	if run, ok := latest[name]; ok && !failedWithoutStart(ev) && (ev.LastStartedAt == nil || !run.StartedAt.Before(*ev.LastStartedAt)) {
		t := run.StartedAt.UTC()
		ev.LastStartedAt = &t
		ev.LastStatus = run.Status
		ev.LastTrigger = run.Trigger
		if !run.FinishedAt.IsZero() {
			f := run.FinishedAt.UTC()
			ev.LastFinishedAt = &f
		}
	}
	lastTrigger := instant(timer.Attrs["last_trigger"])
	active := svc.Attrs["active_state"] == "active" || svc.Attrs["active_state"] == "activating"
	switch {
	case !found || timer.Attrs["active_state"] != "active" || timer.Attrs["unit_file_state"] == "disabled" || timer.Attrs["unit_file_state"] == "masked":
		ev.State = StateTimerInactive
	case active:
		ev.State = StateRunning
		ev.RunningSince = instant(svc.Attrs["active_since"])
		if ev.RunningSince == nil {
			ev.RunningSince = instant(svc.Attrs["exec_main_start"])
		}
	case ev.NextExpectedAt != nil && now.After(ev.NextExpectedAt.Add(TimerLateMargin)) &&
		(lastTrigger == nil || lastTrigger.Before(*ev.NextExpectedAt)) &&
		(ev.LastStartedAt == nil || ev.LastStartedAt.Before(*ev.NextExpectedAt)):
		ev.State = StateOverdue
		ev.OverdueSeconds = int64(now.Sub(*ev.NextExpectedAt) / time.Second)
	case ev.LastStartedAt == nil && lastTrigger == nil && ev.LastStatus == "":
		ev.State = StateNeverRun
	default:
		ev.State = StateOnTime
	}
	return ev
}

// failedWithoutStart reports a failed activation that never started a
// process. It is the latest outcome, so no earlier Job may replace it and no
// start time is attached to it.
func failedWithoutStart(ev Evaluation) bool {
	return ev.LastStartedAt == nil && ev.LastStatus == schema.JobFailed
}

// mergeDeclared applies a declaration to a timer evaluation. The declared
// cadence is evaluated against anchor, the most recent start known from either
// side (a Job start still anchors it when the latest activation failed before
// starting a process).
// A running service wins (the run in progress is the expected one); otherwise
// a declared overdue is never hidden by the timer, and the timer's own state
// is kept when the declaration is satisfied.
func mergeDeclared(ev Evaluation, d Declaration, anchor *time.Time, now time.Time) Evaluation {
	ev.EverySeconds = int64(d.Every / time.Second)
	ev.GraceSeconds = int64(d.Grace / time.Second)
	if ev.State == StateRunning || anchor == nil {
		// No known start: the declared cadence has no anchor, so the timer's
		// verdict (never run, overdue, inactive) stands.
		return ev
	}
	next := anchor.Add(d.Every)
	if !now.After(next.Add(d.Grace)) {
		return ev
	}
	overdue := int64(now.Sub(next) / time.Second)
	if ev.State != StateOverdue || overdue > ev.OverdueSeconds {
		ev.State = StateOverdue
		ev.OverdueSeconds = overdue
		ev.NextExpectedAt = &next
	}
	return ev
}
