package hubapi

import (
	"context"
	"strings"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schedule"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

// Inventories are republished at most every five minutes even when unchanged.
const systemdInventoryMaxAge = 15 * time.Minute

type ServiceSummary struct {
	Unit        string     `json:"unit"`
	Description string     `json:"description,omitempty"`
	ActiveState string     `json:"active_state"`
	SubState    string     `json:"sub_state"`
	ActiveSince *time.Time `json:"active_since,omitempty"`
	LastResult  string     `json:"last_result,omitempty"`
	Origin      string     `json:"origin"`
	Visible     bool       `json:"visible"`
	Stale       bool       `json:"stale"`
}

// Inventory attributes the agent's GitHub Actions runner recognizer adds to a
// service item (internal/collector/systemd/recognizer.go; the hub does not
// import the collector, systemd_summary_test.go keeps both in step).
const (
	attrRecognizer                = "recognizer"
	attrRunnerID                  = "runner_id"
	attrRunnerScope               = "runner_scope"
	attrRunnerName                = "runner_name"
	attrRunnerActivity            = "runner_activity"
	attrRunnerBusySince           = "runner_busy_since"
	recognizerGitHubActionsRunner = "github_actions_runner"
)

// Runner statuses in runners[]. idle, busy and unknown are what the agent
// observed in the runner's control group; down means its service is not up,
// whatever the agent last observed.
const (
	RunnerStatusIdle    = "idle"
	RunnerStatusBusy    = "busy"
	RunnerStatusUnknown = "unknown"
	RunnerStatusDown    = "down"
)

// RunnerSummary is one self-hosted GitHub Actions runner installed as a
// service (ADR-0031). Which workflow or pull request it is running is not
// known to the host and is out of scope.
type RunnerSummary struct {
	Unit string `json:"unit"`
	// ID is the raw "<scope>.<name>" part of the unit name, always present:
	// the runner's stable identity, and what to show when Scope and Name are
	// not determined.
	ID string `json:"id"`
	// Name and Scope are empty when the unit name does not determine them:
	// the installer keeps dots in "<owner>-<repo>" and the runner name may
	// have them, so with more than one dot the boundary is unknown; and a
	// name the installer shortened is not the real one.
	Name string `json:"name"`
	// Scope is the raw "<owner>-<repo>" (or "<org>") part of the unit name:
	// owners and repositories may contain dashes, so it is never split.
	Scope        string     `json:"scope"`
	ServiceState string     `json:"service_state"`
	SubState     string     `json:"sub_state"`
	Status       string     `json:"status"`
	BusySince    *time.Time `json:"busy_since,omitempty"`
	ActiveSince  *time.Time `json:"active_since,omitempty"`
	Origin       string     `json:"origin"`
	Visible      bool       `json:"visible"`
	Stale        bool       `json:"stale"`
}

// unitUp mirrors the agent's systemd.UnitUp: the unit's processes are (or
// are about to be) running.
func unitUp(activeState string) bool {
	switch activeState {
	case "active", "activating", "reloading", "refreshing":
		return true
	}
	return false
}

// runnerSummary derives a runner from a service item the agent recognized;
// ok is false for any other service. A runner whose service is not up is
// reported down rather than omitted; an up runner without a recognised
// activity is unknown, never assumed idle.
func runnerSummary(item schema.InventoryItem, svc ServiceSummary) (RunnerSummary, bool) {
	a := item.Attrs
	if a[attrRecognizer] != recognizerGitHubActionsRunner {
		return RunnerSummary{}, false
	}
	r := RunnerSummary{
		Unit: item.ID, ID: a[attrRunnerID], Name: a[attrRunnerName], Scope: a[attrRunnerScope],
		ServiceState: a["active_state"], SubState: a["sub_state"], ActiveSince: svc.ActiveSince,
		Origin: svc.Origin, Visible: svc.Visible, Stale: svc.Stale,
	}
	if r.ID == "" {
		// An agent that predates runner_id: the same raw part, from the unit.
		r.ID = strings.TrimSuffix(strings.TrimPrefix(item.ID, "actions.runner."), ".service")
	}
	switch activity := a[attrRunnerActivity]; {
	case !unitUp(r.ServiceState):
		r.Status = RunnerStatusDown
	case activity == RunnerStatusIdle || activity == RunnerStatusBusy:
		r.Status = activity
	default:
		r.Status = RunnerStatusUnknown
	}
	if r.Status == RunnerStatusBusy {
		r.BusySince = inventoryTime(a[attrRunnerBusySince])
	}
	return r, true
}

func visibleUnit(item schema.InventoryItem, overrides map[string]bool) bool {
	if v, ok := overrides[item.ID]; ok {
		return v
	}
	return item.Attrs["origin"] == "operator"
}
func inventoryTime(value string) *time.Time {
	v, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return nil
	}
	v = v.UTC()
	return &v
}
func (s *Server) systemdSummary(ctx context.Context, host string, declared []schedule.Declaration, runs []schema.Job, now time.Time, all bool) ([]schedule.Evaluation, []ServiceSummary, []RunnerSummary, error) {
	timers, haveTimers, err := s.Inventories.GetInventory(ctx, host, schema.InventorySystemdTimer)
	if err != nil {
		return nil, nil, nil, err
	}
	services, haveServices, err := s.Inventories.GetInventory(ctx, host, schema.InventorySystemdService)
	if err != nil {
		return nil, nil, nil, err
	}
	overrides := map[string]bool{}
	if store, ok := s.Inventories.(unitVisibilityStore); ok {
		overrides, err = store.UnitVisibility(ctx, host)
		if err != nil {
			return nil, nil, nil, err
		}
	}
	names := make([]string, 0, len(timers.Items))
	for _, item := range timers.Items {
		if name, ok := schedule.TimerJob(item); ok {
			names = append(names, name)
		}
	}
	for _, d := range declared {
		names = append(names, d.Job)
	}
	if lister, ok := s.Jobs.(LatestJobsByNameLister); ok && len(names) > 0 {
		latest, err := lister.LatestJobsByName(ctx, host, names)
		if err != nil {
			return nil, nil, nil, err
		}
		runs = append(append([]schema.Job{}, runs...), latest...)
	}
	staleTimers := !haveTimers || now.Sub(timers.ReportedAt) > systemdInventoryMaxAge
	staleServices := !haveServices || now.Sub(services.ReportedAt) > systemdInventoryMaxAge
	byJob := map[string]schema.InventoryItem{}
	for _, t := range timers.Items {
		if name, ok := schedule.TimerJob(t); ok {
			byJob[name] = t
		}
	}
	isDeclared := make(map[string]bool, len(declared))
	for _, d := range declared {
		isDeclared[d.Job] = true
	}
	evaluated := schedule.EvaluateSystemd(declared, runs, timers.Items, services.Items, now)
	jobs := make([]schedule.Evaluation, 0, len(evaluated))
	for _, e := range evaluated {
		if len(declared) == 0 && e.Source != schedule.SourceSystemd {
			continue
		}
		// An explicit declaration is always visible, whatever the timer's
		// origin or override: hiding it would also hide its overdue alert.
		e.Visible = true
		if t, ok := byJob[e.Job]; ok {
			e.Stale = staleTimers || staleServices
			if !isDeclared[e.Job] {
				e.Visible = visibleUnit(t, overrides)
				if !all && !e.Visible {
					continue
				}
			}
		}
		jobs = append(jobs, e)
	}
	out := make([]ServiceSummary, 0, len(services.Items))
	runners := []RunnerSummary{}
	for _, item := range services.Items {
		visible := visibleUnit(item, overrides)
		if !all && !visible {
			continue
		}
		a := item.Attrs
		svc := ServiceSummary{Unit: item.ID, Description: a["description"], ActiveState: a["active_state"], SubState: a["sub_state"], Origin: a["origin"], Visible: visible, Stale: staleServices}
		if a["active_state"] == "active" || a["active_state"] == "activating" {
			svc.ActiveSince = inventoryTime(a["active_since"])
			if svc.ActiveSince == nil {
				svc.ActiveSince = inventoryTime(a["exec_main_start"])
			}
		}
		if a["active_state"] == "failed" {
			svc.LastResult = a["result"]
		}
		out = append(out, svc)
		if runner, ok := runnerSummary(item, svc); ok {
			runners = append(runners, runner)
		}
	}
	return jobs, out, runners, nil
}
