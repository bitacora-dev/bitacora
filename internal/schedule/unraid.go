// SPDX-License-Identifier: Apache-2.0

package schedule

import (
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// SourceUnraidUserScripts is the evaluation source of the Unraid User
// Scripts discovery (ADR-0034, amending ADR-0031).
const SourceUnraidUserScripts = schema.SourceUnraidUserScripts

const (
	// StateEventTriggered: the script runs on an array event (start, stop,
	// first start), so there is no expected hour and it is never overdue
	// (ADR-0034 section 2, amending ADR-0031).
	StateEventTriggered State = "event_triggered"
	// StateNotEvaluated: lateness is not computed because what it would be
	// computed from is not trusted — the source's snapshot is stale or
	// degraded, the folder or the schedule could not be read, or the cron
	// expression is not understood. It is never presented as on time nor as
	// late (ADR-0034 sections 2 and 4: "sin cálculo de atraso", "sin aviso
	// de atraso").
	StateNotEvaluated State = "not_evaluated"
)

// UserScriptLateMargin is the timer rule's margin plus the collector's own
// 60 s cadence: a script's start is only seen on the next cycle after it is
// written to its log (ADR-0034 section 5).
const UserScriptLateMargin = TimerLateMargin + time.Minute

// userScriptCadence is ADR-0034 section 2's fixed cadence for the plugin's
// presets: every and grace, independent of the hour Unraid's crontab runs
// them at.
var userScriptCadence = map[string]Declaration{
	schema.UserScriptScheduleHourly:  {Every: time.Hour, Grace: time.Hour},
	schema.UserScriptScheduleDaily:   {Every: 24 * time.Hour, Grace: 2 * time.Hour},
	schema.UserScriptScheduleWeekly:  {Every: 7 * 24 * time.Hour, Grace: 6 * time.Hour},
	schema.UserScriptScheduleMonthly: {Every: 31 * 24 * time.Hour, Grace: 24 * time.Hour},
}

// EvaluateUnraidUserScripts evaluates one host's unraid_user_script snapshot
// against the runs the hub knows (ADR-0034 section 2). stale is true when
// the snapshot is older than the hub accepts or the agent reported that its
// last read failed: then nothing is judged late.
//
// Runs whose job_name is not in the snapshot but whose trigger is this
// source's are scripts deleted or renamed in the plugin: they are returned
// as undeclared, which counts for nothing.
func EvaluateUnraidUserScripts(inv schema.Inventory, runs []schema.Job, now time.Time, stale bool) []Evaluation {
	// Only this source's runs, and none that starts after now plus the skew
	// (ADR-0034; a forged 2099 start would anchor the script forever). A
	// declared job that shares a script's name keeps its own runs in its
	// own evaluation, so one run never counts twice.
	horizon := now.Add(schema.UserScriptMaxStartAhead)
	latest := make(map[string]schema.Job, len(runs))
	for _, r := range runs {
		if r.Trigger != schema.TriggerUnraidUserScripts || r.StartedAt.After(horizon) {
			continue
		}
		if cur, ok := latest[r.JobName]; !ok || r.StartedAt.After(cur.StartedAt) || (r.StartedAt.Equal(cur.StartedAt) && r.ID > cur.ID) {
			latest[r.JobName] = r
		}
	}
	items := inv.Items
	if len(items) > schema.UserScriptsMaxItems {
		items = items[:schema.UserScriptsMaxItems]
	}
	out := make([]Evaluation, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, item := range items {
		// Ingest enforces ADR-0034 section 3; the clamp holds for snapshots
		// stored before it did.
		item.ID = schema.UserScriptClampText(item.ID, schema.UserScriptMaxIDRunes)
		if item.ID == "" || seen[item.ID] {
			continue
		}
		seen[item.ID] = true
		run, hasRun := latest[item.ID]
		out = append(out, evaluateUserScript(item, run, hasRun, now, stale))
	}
	for name, run := range latest {
		if seen[name] {
			continue
		}
		last := run.StartedAt.UTC()
		out = append(out, Evaluation{Job: name, Source: SourceUnraidUserScripts, State: StateUndeclared, Visible: true, LastStartedAt: &last, LastStatus: run.Status, LastTrigger: run.Trigger})
	}
	sortEvaluations(out)
	return out
}

func evaluateUserScript(item schema.InventoryItem, run schema.Job, hasRun bool, now time.Time, stale bool) Evaluation {
	a := item.Attrs
	ev := Evaluation{
		Job:                  item.ID,
		Name:                 schema.UserScriptClampText(item.Name, schema.UserScriptMaxNameRunes),
		Source:               SourceUnraidUserScripts,
		Description:          schema.UserScriptClampText(a[schema.UserScriptAttrDescription], schema.UserScriptMaxDescriptionRunes),
		Unreadable:           a[schema.UserScriptAttrUnreadable] == "true",
		ScheduleUnreadable:   a[schema.UserScriptAttrScheduleUnreadable] == "true",
		RunningUnverified:    a[schema.UserScriptAttrRunningUnverified] == "true",
		RequiresArrayStarted: a[schema.UserScriptAttrRequiresArrayStarted] == "true",
		SkipsDuringParity:    a[schema.UserScriptAttrSkipsDuringParity] == "true",
		ForegroundOnly:       a[schema.UserScriptAttrForegroundOnly] == "true",
		Visible:              true,
		Stale:                stale,
	}
	if k := a[schema.UserScriptAttrScheduleKind]; schema.ValidUserScriptScheduleKind(k) {
		ev.ScheduleKind = k
	}
	if sched, ok := a[schema.UserScriptAttrSchedule]; ok {
		if schema.ValidUserScriptSchedule(sched) {
			ev.Schedule = sched
		} else {
			ev.ScheduleUnreadable = true
		}
	}
	horizon := now.Add(schema.UserScriptMaxStartAhead)
	// The most recent start known from either side: the agent's snapshot
	// (what the log showed) or the hub's stored runs (what survives a
	// reboot, which empties /tmp). On a tie the stored run wins: it carries
	// its trigger. A start past the horizon is ignored on either side.
	if t := instant(a[schema.UserScriptAttrLastStartedAt]); t != nil && !t.After(horizon) {
		ev.LastStartedAt = t
		ev.LastFinishedAt = instant(a[schema.UserScriptAttrLastFinishedAt])
		if st := a[schema.UserScriptAttrLastStatus]; schema.ValidUserScriptLastStatus(st) {
			ev.LastStatus = schema.JobStatus(st)
			ev.LastTrigger = schema.TriggerUnraidUserScripts
		}
	}
	if hasRun && (ev.LastStartedAt == nil || !run.StartedAt.Before(*ev.LastStartedAt)) {
		start := run.StartedAt.UTC()
		ev.LastStartedAt = &start
		ev.LastFinishedAt = nil
		if !run.FinishedAt.IsZero() {
			f := run.FinishedAt.UTC()
			ev.LastFinishedAt = &f
		}
		ev.LastStatus, ev.LastTrigger = run.Status, run.Trigger
	}

	switch {
	case stale || ev.Unreadable:
		ev.State = StateNotEvaluated
		return ev
	case instant(a[schema.UserScriptAttrRunningSince]) != nil:
		ev.State = StateRunning
		ev.RunningSince = instant(a[schema.UserScriptAttrRunningSince])
		return ev
	}
	switch ev.ScheduleKind {
	case schema.UserScriptScheduleDisabled, schema.UserScriptScheduleManualOnly:
		ev.State = StateTimerInactive
	case schema.UserScriptScheduleArrayStart, schema.UserScriptScheduleArrayStop, schema.UserScriptScheduleFirstArrayStart:
		ev.State = StateEventTriggered
	case schema.UserScriptScheduleHourly, schema.UserScriptScheduleDaily, schema.UserScriptScheduleWeekly, schema.UserScriptScheduleMonthly:
		d := userScriptCadence[ev.ScheduleKind]
		ev.EverySeconds, ev.GraceSeconds = int64(d.Every/time.Second), int64(d.Grace/time.Second)
		if ev.LastStartedAt == nil {
			ev.State = StateNeverRun
			break
		}
		next := ev.LastStartedAt.Add(d.Every)
		ev.NextExpectedAt = &next
		if now.After(next.Add(d.Grace)) {
			ev.State, ev.OverdueSeconds = StateOverdue, int64(now.Sub(next)/time.Second)
		} else {
			ev.State = StateOnTime
		}
	case schema.UserScriptScheduleCron:
		next := instant(a[schema.UserScriptAttrNextExpected])
		if ev.ScheduleUnreadable || ev.Schedule == "" || next == nil {
			ev.State = StateNotEvaluated // not understood: no date, no lateness
			break
		}
		ev.NextExpectedAt = next
		switch {
		case now.After(next.Add(UserScriptLateMargin)) && (ev.LastStartedAt == nil || ev.LastStartedAt.Before(*next)):
			ev.State, ev.OverdueSeconds = StateOverdue, int64(now.Sub(*next)/time.Second)
		case ev.LastStartedAt == nil:
			ev.State = StateNeverRun
		default:
			ev.State = StateOnTime
		}
	default:
		ev.State = StateNotEvaluated
	}
	return ev
}

// NeedsAttention is whether an evaluation counts in the fleet's attention
// counter and the panel's header: overdue, never run, or a last run that
// failed, timed out or was killed. Three exceptions, all of ADR-0034: a
// discovered script with no known run is "no record since boot" (/tmp is
// emptied on every reboot), not evidence of a miss; a manual abort from the
// plugin is not a problem (owner answer 8); and stale, not evaluated or
// undeclared entries claim nothing.
func (e Evaluation) NeedsAttention() bool {
	switch {
	case e.Stale, e.State == StateUndeclared, e.State == StateNotEvaluated:
		return false
	case e.State == StateOverdue:
		return true
	case e.State == StateNeverRun:
		return e.Source != SourceUnraidUserScripts
	}
	return e.LastRunNeedsAttention()
}
