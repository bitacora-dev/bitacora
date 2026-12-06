package hubapi

import (
	"context"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func TestSystemdSummaryVisibilityAndStaleness(t *testing.T) {
	now := time.Now().UTC()
	inv := &fakeInventories{byHostKind: map[string]schema.Inventory{
		"h/systemd_timer":   {ReportedAt: now, Items: []schema.InventoryItem{{ID: "backup.timer", Attrs: schema.Labels{"unit": "backup.service", "active_state": "active", "origin": "operator", "next_elapse": now.Add(time.Hour).Format(time.RFC3339)}}, {ID: "apt.timer", Attrs: schema.Labels{"unit": "apt.service", "active_state": "active", "origin": "vendor"}}}},
		"h/systemd_service": {ReportedAt: now.Add(-time.Hour), Items: []schema.InventoryItem{{ID: "backup.service", Attrs: schema.Labels{"active_state": "active", "origin": "operator", "exec_main_start": now.Add(-time.Minute).Format(time.RFC3339)}}, {ID: "apt.service", Attrs: schema.Labels{"origin": "vendor"}}}},
	}}
	srv := &Server{Inventories: inv}
	jobs, services, err := srv.systemdSummary(t.Context(), "h", nil, nil, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].Source != "systemd" || !jobs[0].Stale || len(services) != 1 || !services[0].Stale {
		t.Fatalf("jobs %+v services %+v", jobs, services)
	}
	jobs, services, err = srv.systemdSummary(t.Context(), "h", nil, nil, now, true)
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
	jobs, services, err := (&Server{Inventories: f}).systemdSummary(t.Context(), "h", nil, nil, now, false)
	if err != nil || len(jobs) != 1 || jobs[0].Job != "vendor" || len(services) != 1 || services[0].Unit != "vendor.service" {
		t.Fatalf("jobs %+v services %+v err %v", jobs, services, err)
	}
}
