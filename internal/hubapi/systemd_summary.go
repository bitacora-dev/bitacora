package hubapi

import (
	"context"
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
func (s *Server) systemdSummary(ctx context.Context, host string, declared []schedule.Declaration, runs []schema.Job, now time.Time, all bool) ([]schedule.Evaluation, []ServiceSummary, error) {
	timers, haveTimers, err := s.Inventories.GetInventory(ctx, host, schema.InventorySystemdTimer)
	if err != nil {
		return nil, nil, err
	}
	services, haveServices, err := s.Inventories.GetInventory(ctx, host, schema.InventorySystemdService)
	if err != nil {
		return nil, nil, err
	}
	overrides := map[string]bool{}
	if store, ok := s.Inventories.(unitVisibilityStore); ok {
		overrides, err = store.UnitVisibility(ctx, host)
		if err != nil {
			return nil, nil, err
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
			return nil, nil, err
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
	}
	return jobs, out, nil
}
