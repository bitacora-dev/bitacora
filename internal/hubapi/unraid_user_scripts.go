package hubapi

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schedule"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

// Manifest keys this summary reads (ADR-0004, ADR-0034 section 4).
const (
	userScriptsCapability = "jobs.unraid_user_scripts"
	unraidArrayCapability = "storage.unraid_array"
)

// userScriptsMaxAge is three republish intervals of the collector (it
// resends an unchanged snapshot every five minutes): past it, with no read
// failure known, the agent is "not reported" (ADR-0034 section 4, as
// ADR-0033 does).
const userScriptsMaxAge = 15 * time.Minute

// The states of UnraidUserScriptsSummary.State, one per row of ADR-0034
// section 4's table (the per-script rows are flags on each evaluation).
const (
	// UserScriptsNotApplicable: the host is not Unraid. Nothing is shown.
	UserScriptsNotApplicable = "not_applicable"
	// UserScriptsPluginNotInstalled: Unraid without the User Scripts plugin.
	UserScriptsPluginNotInstalled = "plugin_not_installed"
	// UserScriptsNoScripts: the plugin is installed and its scripts
	// directory was read: it has no script. A verified zero.
	UserScriptsNoScripts = "no_scripts"
	// UserScriptsDegraded: the agent could not read the scripts directory
	// after its last snapshot (that snapshot is then stale and nothing is
	// judged late), or the snapshot left entries out (colliding or empty
	// ids, more than 200 scripts). Degraded says which.
	UserScriptsDegraded = "degraded"
	// UserScriptsNotReported: an Unraid host whose agent does not report the
	// scripts: an older agent, the collector disabled, or no snapshot for
	// three intervals with no read failure known.
	UserScriptsNotReported = "not_reported"
	// UserScriptsCurrent: a current snapshot with at least one script.
	UserScriptsCurrent = "current"
)

// UnraidUserScriptsSummary is the capability block of GET /v1/summary for
// the Unraid User Scripts source (ADR-0034 section 4). The scripts
// themselves are in scheduled_jobs, with source unraid_user_scripts.
type UnraidUserScriptsSummary struct {
	State string `json:"state"`
	// Degraded lists the reasons, in state degraded only: the agent's read
	// failure (scripts_dir_missing, scripts_dir_unreadable) or the
	// snapshot's own (id_collision, invalid_id, too_many_scripts).
	Degraded []string `json:"degraded,omitempty"`
	// Stale: the scripts shown come from a snapshot the hub no longer
	// treats as current; none of them is judged late.
	Stale bool `json:"stale,omitempty"`
	// ReportedAt is the agent's instant of the snapshot shown, if any.
	ReportedAt *time.Time `json:"reported_at,omitempty"`
	// Scripts is how many scripts that snapshot lists; absent without one.
	Scripts *int `json:"scripts,omitempty"`
}

// closed sets of the reasons the hub passes through; anything else an agent
// sends is dropped rather than shown.
var (
	userScriptsFailureReasons = map[string]bool{
		schema.UserScriptsReadFailedMissing:    true,
		schema.UserScriptsReadFailedUnreadable: true,
	}
	userScriptsHeaderReasons = map[string]bool{
		schema.UserScriptsDegradedIDCollision:    true,
		schema.UserScriptsDegradedInvalidID:      true,
		schema.UserScriptsDegradedTooManyScripts: true,
	}
)

// unraidUserScripts builds the capability block and the scripts'
// evaluations for one host as of now. recent are the runs the summary
// already read; the latest run of each script is looked up on top of them.
func (s *Server) unraidUserScripts(ctx context.Context, hostID string, recent []schema.Job, now time.Time) (UnraidUserScriptsSummary, []schedule.Evaluation, error) {
	out := UnraidUserScriptsSummary{}
	declared, available, _, err := s.capabilityStatus(ctx, hostID, userScriptsCapability)
	if err != nil {
		return out, nil, err
	}
	_, isUnraid, _, err := s.capabilityStatus(ctx, hostID, unraidArrayCapability)
	if err != nil {
		return out, nil, err
	}
	if declared && !available {
		out.State = UserScriptsNotApplicable
		if isUnraid {
			out.State = UserScriptsPluginNotInstalled
		}
		return out, nil, nil
	}

	var inv schema.Inventory
	var haveInv bool
	if s.Inventories != nil {
		inv, haveInv, err = s.Inventories.GetInventory(ctx, hostID, schema.InventoryUnraidUserScript)
		if err != nil {
			return out, nil, err
		}
	}
	if !declared && !haveInv {
		out.State = UserScriptsNotApplicable
		if isUnraid {
			out.State = UserScriptsNotReported
		}
		return out, nil, nil
	}

	failure, failed, err := s.latestUserScriptsFailure(ctx, hostID, now)
	if err != nil {
		return out, nil, err
	}
	if haveInv {
		reported := inv.ReportedAt
		n := len(inv.Items)
		out.ReportedAt, out.Scripts = &reported, &n
	}
	switch {
	case failed && (!haveInv || failure.TS.After(inv.ReportedAt)):
		out.State, out.Stale = UserScriptsDegraded, true
		if reason := failure.Attrs["reason"]; userScriptsFailureReasons[reason] {
			out.Degraded = []string{reason}
		}
	case !haveInv:
		out.State = UserScriptsNotReported
	case now.Sub(inv.ReportedAt) > userScriptsMaxAge:
		out.State, out.Stale = UserScriptsNotReported, true
	case headerDegradations(inv) != nil:
		out.State, out.Degraded = UserScriptsDegraded, headerDegradations(inv)
	case len(inv.Items) == 0:
		out.State = UserScriptsNoScripts
	default:
		out.State = UserScriptsCurrent
	}
	if !haveInv {
		return out, nil, nil
	}

	runs := recent
	if lister, ok := s.Jobs.(LatestJobsByNameLister); ok && len(inv.Items) > 0 {
		names := make([]string, 0, len(inv.Items))
		for _, it := range inv.Items {
			names = append(names, it.ID)
		}
		latest, err := lister.LatestJobsByName(ctx, hostID, names)
		if err != nil {
			return out, nil, err
		}
		runs = append(append([]schema.Job{}, recent...), latest...)
	}
	return out, schedule.EvaluateUnraidUserScripts(inv, runs, now, out.Stale), nil
}

// headerDegradations returns the snapshot's own degradations, sorted, keeping
// only known values; nil when there are none.
func headerDegradations(inv schema.Inventory) []string {
	var out []string
	for _, r := range strings.Split(inv.Attrs[schema.UserScriptsHeaderDegraded], ",") {
		if userScriptsHeaderReasons[r] {
			out = append(out, r)
		}
	}
	sort.Strings(out)
	return out
}

// latestUserScriptsFailure is the newest read-failure event the agent sent
// within the event lookback. The upper bound tolerates an agent clock a
// minute ahead, the same clock the snapshot's reported_at comes from.
func (s *Server) latestUserScriptsFailure(ctx context.Context, hostID string, now time.Time) (schema.Event, bool, error) {
	if s.Events == nil {
		return schema.Event{}, false, nil
	}
	events, _, err := s.Events.ListEventPage(ctx, now.Add(-collectorStopsLookback), now.Add(time.Minute), hostID, "", schema.UserScriptsReadFailedEventType, 1, 0)
	if err != nil || len(events) == 0 {
		return schema.Event{}, false, err
	}
	return events[0], true, nil
}

// mergeUserScripts adds the scripts' evaluations to the scheduled jobs. A
// run of a script is listed once: an "undeclared" entry the declared-job
// evaluation made for it (its name is a script, or its trigger is this
// source's) is dropped in favour of the script's own evaluation.
func mergeUserScripts(scheduled, scripts []schedule.Evaluation) []schedule.Evaluation {
	if len(scripts) == 0 {
		return scheduled
	}
	isScript := make(map[string]bool, len(scripts))
	for _, ev := range scripts {
		isScript[ev.Job] = true
	}
	out := make([]schedule.Evaluation, 0, len(scheduled)+len(scripts))
	for _, ev := range scheduled {
		if ev.State == schedule.StateUndeclared && (isScript[ev.Job] || ev.LastTrigger == schema.TriggerUnraidUserScripts) {
			continue
		}
		out = append(out, ev)
	}
	out = append(out, scripts...)
	schedule.Sort(out)
	return out
}
