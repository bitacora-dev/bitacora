package schedule

import (
	"strings"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// TimerLateMargin allows for collection and transport delays (the default
// collector interval is 30 seconds) without delaying a missed run for long.
const TimerLateMargin = 2 * time.Minute

func instant(v string) *time.Time {
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return nil
	}
	t = t.UTC()
	return &t
}

// EvaluateSystemd gives discovered timers precedence over declarations.
func EvaluateSystemd(declared []Declaration, runs []schema.Job, timers, services []schema.InventoryItem, now time.Time) []Evaluation {
	base := Evaluate(declared, runs, now)
	serviceByName := make(map[string]schema.InventoryItem, len(services))
	for _, s := range services {
		serviceByName[s.ID] = s
	}
	latest := map[string]schema.Job{}
	for _, r := range runs {
		if v, ok := latest[r.JobName]; !ok || r.StartedAt.After(v.StartedAt) {
			latest[r.JobName] = r
		}
	}
	result := make(map[string]Evaluation, len(base)+len(timers))
	for _, e := range base {
		result[e.Job] = e
	}
	order := make([]string, 0, len(timers))
	for _, timer := range timers {
		unit := timer.Attrs["unit"]
		if !strings.HasSuffix(unit, ".service") {
			continue
		}
		name := strings.TrimSuffix(unit, ".service")
		if _, exists := result[name]; !exists {
			order = append(order, name)
		}
		svc, found := serviceByName[unit]
		ev := Evaluation{Job: name, Source: "systemd", Origin: timer.Attrs["origin"], Schedule: strings.Trim(strings.Join([]string{timer.Attrs["calendar"], timer.Attrs["monotonic"]}, " "), " "), NextExpectedAt: instant(timer.Attrs["next_elapse"])}
		ev.LastStartedAt = instant(svc.Attrs["exec_main_start"])
		ev.LastFinishedAt = instant(svc.Attrs["exec_main_exit"])
		ev.LastResult = svc.Attrs["result"]
		if run, ok := latest[name]; ok && (ev.LastStartedAt == nil || !run.StartedAt.Before(*ev.LastStartedAt)) {
			t := run.StartedAt.UTC()
			ev.LastStartedAt = &t
			ev.LastStatus = run.Status
			if !run.FinishedAt.IsZero() {
				f := run.FinishedAt.UTC()
				ev.LastFinishedAt = &f
			}
		}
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
		case ev.NextExpectedAt != nil && now.After(ev.NextExpectedAt.Add(TimerLateMargin)) && (instant(timer.Attrs["last_trigger"]) == nil || instant(timer.Attrs["last_trigger"]).Before(*ev.NextExpectedAt)) && (ev.LastStartedAt == nil || ev.LastStartedAt.Before(*ev.NextExpectedAt)):
			ev.State = StateOverdue
			ev.OverdueSeconds = int64(now.Sub(*ev.NextExpectedAt) / time.Second)
		case ev.LastStartedAt == nil && instant(timer.Attrs["last_trigger"]) == nil:
			ev.State = StateNeverRun
		default:
			ev.State = StateOnTime
		}
		result[name] = ev
	}
	out := make([]Evaluation, 0, len(result))
	seen := map[string]bool{}
	for _, e := range base {
		if !seen[e.Job] {
			out = append(out, result[e.Job])
			seen[e.Job] = true
		}
	}
	for _, n := range order {
		if !seen[n] {
			out = append(out, result[n])
			seen[n] = true
		}
	}
	return out
}
