package hubapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector/systemd"
	"github.com/bitacora-dev/bitacora/internal/hubapi"
	"github.com/bitacora-dev/bitacora/internal/metricstore"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
)

// TestSummaryRunners stores a service inventory shaped by the agent's
// recognizer constants in the real SQLite store and reads runners[] back
// through the real summary handler, so a drift between the attribute names
// the agent writes and the ones the hub reads fails here (ADR-0031).
func TestSummaryRunners(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	metrics, err := metricstore.Open(t.TempDir(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { metrics.Close() })
	srv := &hubapi.Server{Metrics: metrics, Events: noEvents{}, Jobs: store, Inventories: store}

	summary := func(query string) hubapi.Summary {
		t.Helper()
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/summary?host_id=host-a&window=1h"+query, nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatal(err)
		}
		if _, ok := raw["runners"]; !ok {
			t.Fatalf("summary has no runners key: %s", rec.Body.String())
		}
		var s hubapi.Summary
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		return s
	}

	if got := summary(""); got.Runners == nil || len(got.Runners) != 0 {
		t.Fatalf("runners without inventory = %#v; want an empty list", got.Runners)
	}

	now := time.Now().UTC().Truncate(time.Second)
	busySince := now.Add(-7 * time.Minute)
	activeSince := now.Add(-48 * time.Hour)
	runner := func(unit, scope, name, active, sub, origin string, extra schema.Labels) schema.InventoryItem {
		a := schema.Labels{
			"active_state": active, "sub_state": sub, "origin": origin,
			systemd.AttrRecognizer: systemd.RecognizerGitHubActionsRunner,
			systemd.AttrRunnerID:   strings.TrimSuffix(strings.TrimPrefix(unit, "actions.runner."), ".service"),
		}
		if scope != "" {
			a[systemd.AttrRunnerScope], a[systemd.AttrRunnerName] = scope, name
		}
		if active == "active" {
			a["active_since"] = activeSince.Format(time.RFC3339)
		}
		for k, v := range extra {
			a[k] = v
		}
		return schema.InventoryItem{ID: unit, Name: unit, Attrs: a}
	}
	inv := schema.Inventory{HostID: "host-a", Kind: schema.InventorySystemdService, ReportedAt: now, Schema: schema.CurrentSchemaVersion, Items: []schema.InventoryItem{
		runner("actions.runner.my-org-my-repo.busy.service", "my-org-my-repo", "busy", "active", "running", "operator",
			schema.Labels{systemd.AttrRunnerActivity: systemd.RunnerBusy, systemd.AttrRunnerBusySince: busySince.Format(time.RFC3339)}),
		runner("actions.runner.my-org-my-repo.idle.service", "my-org-my-repo", "idle", "active", "running", "operator",
			schema.Labels{systemd.AttrRunnerActivity: systemd.RunnerIdle}),
		runner("actions.runner.my-org-my-repo.blind.service", "my-org-my-repo", "blind", "active", "running", "operator",
			schema.Labels{systemd.AttrRunnerActivity: systemd.RunnerUnknown}),
		// A stopped runner is down even if an activity attribute lingers.
		runner("actions.runner.my-org-my-repo.stopped.service", "my-org-my-repo", "stopped", "inactive", "dead", "operator",
			schema.Labels{systemd.AttrRunnerActivity: systemd.RunnerBusy}),
		runner("actions.runner.my-org-my-repo.failed.service", "my-org-my-repo", "failed", "failed", "failed", "operator", nil),
		// A dotted repository: the agent cannot split the unit name, so only
		// the raw id is known.
		runner("actions.runner.acme-my.repo.build-01.service", "", "", "active", "running", "operator",
			schema.Labels{systemd.AttrRunnerActivity: systemd.RunnerIdle}),
		runner("actions.runner.vendor-pkg.hidden.service", "vendor-pkg", "hidden", "active", "running", "vendor",
			schema.Labels{systemd.AttrRunnerActivity: systemd.RunnerIdle}),
		{ID: "ssh.service", Name: "ssh.service", Attrs: schema.Labels{"active_state": "active", "sub_state": "running", "origin": "operator"}},
	}}
	if err := store.UpsertInventory(ctx, inv); err != nil {
		t.Fatal(err)
	}

	got := map[string]hubapi.RunnerSummary{}
	for _, r := range summary("").Runners {
		got[r.ID] = r
		if r.Name != "" {
			got[r.Name] = r
		}
	}
	if len(summary("").Runners) != 6 {
		t.Fatalf("runners = %+v; want the six visible runners", got)
	}
	if r := got["acme-my.repo.build-01"]; r.Unit != "actions.runner.acme-my.repo.build-01.service" || r.Name != "" || r.Scope != "" || r.Status != hubapi.RunnerStatusIdle {
		t.Errorf("ambiguous runner = %+v; want only its id, scope and name not determined", r)
	}
	if r := got["busy"]; r.Status != hubapi.RunnerStatusBusy || r.BusySince == nil || !r.BusySince.Equal(busySince) ||
		r.Scope != "my-org-my-repo" || r.ID != "my-org-my-repo.busy" || r.Unit != "actions.runner.my-org-my-repo.busy.service" ||
		r.ServiceState != "active" || r.ActiveSince == nil || !r.ActiveSince.Equal(activeSince) || r.Stale || !r.Visible {
		t.Errorf("busy runner = %+v", r)
	}
	if r := got["idle"]; r.Status != hubapi.RunnerStatusIdle || r.BusySince != nil {
		t.Errorf("idle runner = %+v", r)
	}
	if r := got["blind"]; r.Status != hubapi.RunnerStatusUnknown {
		t.Errorf("unreadable runner = %+v; want unknown", r)
	}
	if r := got["stopped"]; r.Status != hubapi.RunnerStatusDown || r.BusySince != nil || r.ActiveSince != nil || r.ServiceState != "inactive" {
		t.Errorf("stopped runner = %+v; want down", r)
	}
	if r := got["failed"]; r.Status != hubapi.RunnerStatusDown {
		t.Errorf("failed runner = %+v; want down", r)
	}

	all := summary("&all_units=true").Runners
	if len(all) != 7 {
		t.Fatalf("all_units runners = %+v; want seven", all)
	}
	for _, r := range all {
		if r.Name == "hidden" && (r.Visible || r.Origin != "vendor") {
			t.Errorf("hidden runner = %+v; want visible=false origin=vendor", r)
		}
	}
}
