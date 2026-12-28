package hubapi

import (
	"context"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schedule"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

func TestSystemdSummaryVisibilityAndStaleness(t *testing.T) {
	now := time.Now().UTC()
	inv := &fakeInventories{byHostKind: map[string]schema.Inventory{
		"h/systemd_timer":   {ReportedAt: now, Items: []schema.InventoryItem{{ID: "backup.timer", Attrs: schema.Labels{"unit": "backup.service", "active_state": "active", "origin": "operator", "next_elapse": now.Add(time.Hour).Format(time.RFC3339)}}, {ID: "apt.timer", Attrs: schema.Labels{"unit": "apt.service", "active_state": "active", "origin": "vendor"}}}},
		"h/systemd_service": {ReportedAt: now.Add(-time.Hour), Items: []schema.InventoryItem{{ID: "backup.service", Attrs: schema.Labels{"active_state": "active", "origin": "operator", "exec_main_start": now.Add(-time.Minute).Format(time.RFC3339)}}, {ID: "apt.service", Attrs: schema.Labels{"origin": "vendor"}}}},
	}}
	srv := &Server{Inventories: inv}
	jobs, services, _, err := srv.systemdSummary(t.Context(), "h", nil, nil, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Source != "systemd" || !jobs[0].Stale || len(services) != 1 || !services[0].Stale {
		t.Fatalf("jobs %+v services %+v", jobs, services)
	}
	jobs, services, _, err = srv.systemdSummary(t.Context(), "h", nil, nil, now, true)
	if err != nil || len(jobs) != 2 || len(services) != 2 {
		t.Fatalf("jobs %+v services %+v err %v", jobs, services, err)
	}
}

type visibilityInventories struct {
	*fakeInventories
	overrides map[string]bool
}

func (v *visibilityInventories) UnitVisibility(context.Context, string) (map[string]bool, error) {
	return v.overrides, nil
}
func (v *visibilityInventories) SetUnitVisibility(_ context.Context, _, unit string, visible bool) error {
	v.overrides[unit] = visible
	return nil
}
func (v *visibilityInventories) ClearUnitVisibility(_ context.Context, _, unit string) error {
	delete(v.overrides, unit)
	return nil
}

func TestSystemdSummaryOverrides(t *testing.T) {
	now := time.Now().UTC()
	f := &visibilityInventories{fakeInventories: &fakeInventories{byHostKind: map[string]schema.Inventory{
		"h/systemd_timer":   {ReportedAt: now, Items: []schema.InventoryItem{{ID: "vendor.timer", Attrs: schema.Labels{"unit": "vendor.service", "origin": "vendor", "active_state": "active"}}, {ID: "operator.timer", Attrs: schema.Labels{"unit": "operator.service", "origin": "operator", "active_state": "active"}}}},
		"h/systemd_service": {ReportedAt: now, Items: []schema.InventoryItem{{ID: "vendor.service", Attrs: schema.Labels{"origin": "vendor"}}, {ID: "operator.service", Attrs: schema.Labels{"origin": "operator"}}}},
	}}, overrides: map[string]bool{"vendor.timer": true, "vendor.service": true, "operator.timer": false, "operator.service": false}}
	jobs, services, _, err := (&Server{Inventories: f}).systemdSummary(t.Context(), "h", nil, nil, now, false)
	if err != nil || len(jobs) != 1 || jobs[0].Job != "vendor" || len(services) != 1 || services[0].Unit != "vendor.service" {
		t.Fatalf("jobs %+v services %+v err %v", jobs, services, err)
	}
}

// A job declared under ADR-0030 must survive a hidden vendor timer with the
// same name: it stays visible, keeps its cadence and its overdue state.
func TestSystemdSummaryDeclaredBeatsHiddenTimer(t *testing.T) {
	now := time.Now().UTC()
	day := 24 * time.Hour
	inv := &fakeInventories{byHostKind: map[string]schema.Inventory{
		"h/systemd_timer": {ReportedAt: now, Items: []schema.InventoryItem{
			{ID: "logrotate.timer", Attrs: schema.Labels{"unit": "logrotate.service", "origin": "vendor", "active_state": "active", "next_elapse": now.Add(time.Hour).Format(time.RFC3339)}},
		}},
		"h/systemd_service": {ReportedAt: now, Items: []schema.InventoryItem{
			{ID: "logrotate.service", Attrs: schema.Labels{"origin": "vendor", "active_state": "inactive", "exec_main_start": now.Add(-3 * day).Format(time.RFC3339)}},
		}},
	}}
	f := &visibilityInventories{fakeInventories: inv, overrides: map[string]bool{"logrotate.timer": false}}
	declared := []schedule.Declaration{{Job: "logrotate", Every: day, Grace: time.Hour}, {Job: "backup", Every: day}}
	jobs, _, _, err := (&Server{Inventories: f}).systemdSummary(t.Context(), "h", declared, nil, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 {
		t.Fatalf("jobs %+v", jobs)
	}
	got := map[string]schedule.Evaluation{}
	for _, j := range jobs {
		if !j.Visible {
			t.Fatalf("declared job not flagged visible: %+v", j)
		}
		got[j.Job] = j
	}
	lr := got["logrotate"]
	if lr.State != schedule.StateOverdue || lr.EverySeconds != int64(day/time.Second) || lr.GraceSeconds != 3600 || lr.Source != schedule.SourceSystemd {
		t.Fatalf("logrotate %+v", lr)
	}
	if b := got["backup"]; b.State != schedule.StateNeverRun || b.Source != schedule.SourceDeclared {
		t.Fatalf("backup %+v", b)
	}
	if jobs[0].Job != "logrotate" {
		t.Fatalf("overdue must come first: %+v", jobs)
	}
}

func TestSystemdSummaryRunnersFollowServiceVisibilityAndStaleness(t *testing.T) {
	now := time.Now().UTC()
	runner := func(unit, origin, activity string) schema.InventoryItem {
		return schema.InventoryItem{ID: unit, Attrs: schema.Labels{
			"active_state": "active", "sub_state": "running", "origin": origin,
			attrRecognizer: recognizerGitHubActionsRunner, attrRunnerScope: "o-r", attrRunnerName: unit,
			attrRunnerActivity: activity,
		}}
	}
	f := &visibilityInventories{fakeInventories: &fakeInventories{byHostKind: map[string]schema.Inventory{
		"h/systemd_service": {ReportedAt: now.Add(-time.Hour), Items: []schema.InventoryItem{
			runner("a.service", "operator", "idle"),
			runner("b.service", "vendor", "idle"),
			runner("c.service", "operator", "bogus"),
		}},
	}}, overrides: map[string]bool{"a.service": false, "b.service": true}}
	_, services, runners, err := (&Server{Inventories: f}).systemdSummary(t.Context(), "h", nil, nil, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(services) != 2 || len(runners) != 2 || runners[0].Unit != "b.service" || runners[1].Unit != "c.service" {
		t.Fatalf("services %+v runners %+v", services, runners)
	}
	for _, r := range runners {
		if !r.Stale {
			t.Errorf("runner from a stale inventory not flagged stale: %+v", r)
		}
	}
	if runners[1].Status != RunnerStatusUnknown {
		t.Errorf("unrecognised activity = %q; want unknown", runners[1].Status)
	}
}

func TestRunnerSummaryID(t *testing.T) {
	item := func(unit string, attrs schema.Labels) schema.InventoryItem {
		a := schema.Labels{"active_state": "active", attrRecognizer: recognizerGitHubActionsRunner}
		for k, v := range attrs {
			a[k] = v
		}
		return schema.InventoryItem{ID: unit, Attrs: a}
	}
	// The agent's runner_id is used as is.
	r, ok := runnerSummary(item("actions.runner.acme-my.repo.build-01.service", schema.Labels{attrRunnerID: "acme-my.repo.build-01"}), ServiceSummary{})
	if !ok || r.ID != "acme-my.repo.build-01" || r.Name != "" || r.Scope != "" {
		t.Fatalf("runner = %+v, %v", r, ok)
	}
	// Without it (an older agent), the same raw part comes from the unit name.
	r, ok = runnerSummary(item("actions.runner.acme-widgets.build-01.service", schema.Labels{attrRunnerScope: "acme-widgets", attrRunnerName: "build-01"}), ServiceSummary{})
	if !ok || r.ID != "acme-widgets.build-01" || r.Name != "build-01" || r.Scope != "acme-widgets" {
		t.Fatalf("runner = %+v, %v", r, ok)
	}
}
