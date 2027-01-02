package hubapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schedule"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

const usHost = "01J8X0000000000000000000"

const (
	capsNotUnraid     = `{"storage.unraid_array":{"available":false,"reason":"not running on Unraid"},"jobs.unraid_user_scripts":{"available":false,"reason":"not running on Unraid"}}`
	capsOldAgent      = `{"storage.unraid_array":{"available":true}}`
	capsNoPlugin      = `{"storage.unraid_array":{"available":true},"jobs.unraid_user_scripts":{"available":false,"reason":"User Scripts plugin not installed"}}`
	capsWithPlugin    = `{"storage.unraid_array":{"available":true},"jobs.unraid_user_scripts":{"available":true,"detail":"user.scripts"}}`
	capsOldAgentLinux = `{"storage.unraid_array":{"available":false}}`
)

func usInventory(reported time.Time, header schema.Labels, items ...schema.InventoryItem) schema.Inventory {
	if items == nil {
		items = []schema.InventoryItem{}
	}
	return schema.Inventory{HostID: usHost, Kind: schema.InventoryUnraidUserScript, ReportedAt: reported, Schema: 1, Attrs: header, Items: items}
}

func usItem(id, kind string, attrs schema.Labels) schema.InventoryItem {
	a := schema.Labels{"source": "unraid_user_scripts", "schedule_kind": kind}
	for k, v := range attrs {
		a[k] = v
	}
	return schema.InventoryItem{ID: id, Name: id, Attrs: a}
}

func readFailure(at time.Time, reason string) schema.Event {
	return schema.Event{ID: "ev-" + at.Format(time.RFC3339Nano), TS: at, HostID: usHost, Source: "unraid_user_scripts", Type: schema.UserScriptsReadFailedEventType, Severity: schema.SeverityWarn, Title: "read failed", Attrs: schema.Labels{"reason": reason}, Schema: 1}
}

func usServer(caps string, events []schema.Event, invs ...schema.Inventory) *Server {
	byKey := map[string]schema.Inventory{}
	for _, inv := range invs {
		byKey[inv.HostID+"/"+string(inv.Kind)] = inv
	}
	srv := &Server{Metrics: &fakeMetrics{}, Events: &fakeEvents{events: events}, Inventories: &fakeInventories{byHostKind: byKey}}
	if caps != "" {
		srv.Capabilities = fakeCapabilities{usHost: caps}
	}
	return srv
}

func summaryUserScripts(t *testing.T, srv *Server) (UnraidUserScriptsSummary, []schedule.Evaluation) {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/summary?host_id="+usHost, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("summary: %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		UnraidUserScripts *UnraidUserScriptsSummary `json:"unraid_user_scripts"`
		ScheduledJobs     []schedule.Evaluation     `json:"scheduled_jobs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.UnraidUserScripts == nil {
		t.Fatalf("summary has no unraid_user_scripts: %s", rec.Body.String())
	}
	var scripts []schedule.Evaluation
	for _, ev := range body.ScheduledJobs {
		if ev.Source == schedule.SourceUnraidUserScripts {
			scripts = append(scripts, ev)
		}
	}
	return *body.UnraidUserScripts, scripts
}

// ADR-0034 section 4: every case of the capability table is told apart from
// the API alone, and the panel never gets an invented zero.
func TestSummaryUnraidUserScriptsStates(t *testing.T) {
	now := time.Now()
	fresh := now.Add(-time.Minute)
	old := now.Add(-20 * time.Minute)
	daily := usItem("rotar-registros", "daily", nil)
	cases := []struct {
		name     string
		caps     string
		events   []schema.Event
		invs     []schema.Inventory
		state    string
		degraded []string
		stale    bool
		scripts  *int
		evals    int
		evalSt   schedule.State
	}{
		{name: "not Unraid: nothing to show", caps: capsNotUnraid, state: UserScriptsNotApplicable},
		{name: "no manifest at all", state: UserScriptsNotApplicable},
		{name: "old agent on a non-Unraid host", caps: capsOldAgentLinux, state: UserScriptsNotApplicable},
		{name: "old agent on Unraid: not reported", caps: capsOldAgent, state: UserScriptsNotReported},
		{name: "Unraid without the plugin", caps: capsNoPlugin, state: UserScriptsPluginNotInstalled},
		{name: "plugin gone: an old snapshot is not shown", caps: capsNoPlugin, invs: []schema.Inventory{usInventory(old, nil, daily)}, state: UserScriptsPluginNotInstalled},
		{name: "plugin installed, nothing reported yet", caps: capsWithPlugin, state: UserScriptsNotReported},
		{name: "no scripts: a verified zero", caps: capsWithPlugin, invs: []schema.Inventory{usInventory(fresh, nil)}, state: UserScriptsNoScripts, scripts: intPtr(0)},
		{name: "current", caps: capsWithPlugin, invs: []schema.Inventory{usInventory(fresh, nil, daily)}, state: UserScriptsCurrent, scripts: intPtr(1), evals: 1, evalSt: schedule.StateNeverRun},
		{name: "read failure after the last snapshot: degraded, stale, no lateness", caps: capsWithPlugin, events: []schema.Event{readFailure(now.Add(-30*time.Second), schema.UserScriptsReadFailedUnreadable)}, invs: []schema.Inventory{usInventory(fresh, nil, daily)}, state: UserScriptsDegraded, degraded: []string{"scripts_dir_unreadable"}, stale: true, scripts: intPtr(1), evals: 1, evalSt: schedule.StateNotEvaluated},
		{name: "read failure that persists for more than three intervals still reads degraded", caps: capsWithPlugin, events: []schema.Event{readFailure(old.Add(time.Minute), schema.UserScriptsReadFailedMissing)}, invs: []schema.Inventory{usInventory(old, nil, daily)}, state: UserScriptsDegraded, degraded: []string{"scripts_dir_missing"}, stale: true, scripts: intPtr(1), evals: 1, evalSt: schedule.StateNotEvaluated},
		{name: "read failure with no snapshot ever", caps: capsWithPlugin, events: []schema.Event{readFailure(fresh, schema.UserScriptsReadFailedMissing)}, state: UserScriptsDegraded, degraded: []string{"scripts_dir_missing"}, stale: true},
		{name: "a failure the agent recovered from", caps: capsWithPlugin, events: []schema.Event{readFailure(old, schema.UserScriptsReadFailedUnreadable)}, invs: []schema.Inventory{usInventory(fresh, nil, daily)}, state: UserScriptsCurrent, scripts: intPtr(1), evals: 1, evalSt: schedule.StateNeverRun},
		{name: "silent for three intervals: not reported, stale", caps: capsWithPlugin, invs: []schema.Inventory{usInventory(old, nil, daily)}, state: UserScriptsNotReported, stale: true, scripts: intPtr(1), evals: 1, evalSt: schedule.StateNotEvaluated},
		{name: "colliding folder names: degraded but current", caps: capsWithPlugin, invs: []schema.Inventory{usInventory(fresh, schema.Labels{"degraded": "id_collision,too_many_scripts"}, daily)}, state: UserScriptsDegraded, degraded: []string{"id_collision", "too_many_scripts"}, scripts: intPtr(1), evals: 1, evalSt: schedule.StateNeverRun},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, evals := summaryUserScripts(t, usServer(tc.caps, tc.events, tc.invs...))
			if got.State != tc.state || got.Stale != tc.stale || !reflect.DeepEqual(got.Degraded, tc.degraded) {
				t.Fatalf("summary = %+v, want state %s degraded %v stale %v", got, tc.state, tc.degraded, tc.stale)
			}
			if (got.Scripts == nil) != (tc.scripts == nil) || (got.Scripts != nil && *got.Scripts != *tc.scripts) {
				t.Fatalf("scripts = %v, want %v", got.Scripts, tc.scripts)
			}
			if len(evals) != tc.evals {
				t.Fatalf("evaluations = %+v, want %d", evals, tc.evals)
			}
			if tc.evals > 0 && (evals[0].State != tc.evalSt || evals[0].Stale != tc.stale) {
				t.Fatalf("evaluation = %+v, want state %s stale %v", evals[0], tc.evalSt, tc.stale)
			}
		})
	}
}

func intPtr(v int) *int { return &v }

// The scripts join the same scheduled_jobs list as systemd timers and
// declared jobs, with their display fields, and a script's run is not listed
// a second time as an undeclared job.
func TestSummaryUnraidUserScriptsJoinScheduledJobs(t *testing.T) {
	now := time.Now()
	item := usItem("copia-fotos-nocturna", "cron", schema.Labels{"description": "Copia /mnt/user/fotos al disco externo", "schedule": "0 2 * * *", "next_expected": now.Add(time.Hour).UTC().Format(time.RFC3339)})
	item.Name = "Copia nocturna de fotos"
	declared := schema.Inventory{HostID: usHost, Kind: schema.InventoryScheduledJob, ReportedAt: now, Schema: 1, Items: []schema.InventoryItem{{ID: "backup-db", Name: "backup-db", Attrs: schema.Labels{"every_seconds": "86400", "grace_seconds": "3600"}}}}
	srv := usServer(capsWithPlugin, nil, usInventory(now.Add(-time.Minute), nil, item), declared)
	srv.Jobs = &fakeJobs{jobs: []schema.Job{
		{ID: "j1", JobName: "copia-fotos-nocturna", HostID: usHost, StartedAt: now.Add(-23 * time.Hour), FinishedAt: now.Add(-22 * time.Hour), Status: schema.JobUnknown, Trigger: schema.TriggerUnraidUserScripts, Schema: 1},
		{ID: "j2", JobName: "backup-db", HostID: usHost, StartedAt: now.Add(-time.Hour), FinishedAt: now.Add(-50 * time.Minute), Status: schema.JobSuccess, Schema: 1},
	}}
	req := httptest.NewRequest(http.MethodGet, "/v1/summary?host_id="+usHost, nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	var body struct {
		ScheduledJobs []schedule.Evaluation `json:"scheduled_jobs"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	count := map[string]int{}
	for _, ev := range body.ScheduledJobs {
		count[ev.Job]++
		if ev.Job == "copia-fotos-nocturna" {
			if ev.Source != schedule.SourceUnraidUserScripts || ev.Name != "Copia nocturna de fotos" || ev.Description == "" || ev.ScheduleKind != "cron" || ev.State != schedule.StateOnTime || ev.LastStatus != schema.JobUnknown {
				t.Errorf("script evaluation = %+v", ev)
			}
		}
	}
	if count["copia-fotos-nocturna"] != 1 || count["backup-db"] != 1 {
		t.Fatalf("scheduled jobs = %+v", body.ScheduledJobs)
	}
}

// The fleet attention counter stops counting only declared jobs (ADR-0034
// section 2): an overdue script counts; a script with no known run since
// boot, a manual abort from the plugin (owner answer 8), an unknown result
// and a stale snapshot do not.
func TestFleetCountsUnraidUserScripts(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	ts := func(t time.Time) string { return t.UTC().Format(time.RFC3339) }
	inv := usInventory(now.Add(-time.Minute), nil,
		usItem("atrasado", "cron", schema.Labels{"schedule": "0 2 * * *", "next_expected": ts(now.Add(-time.Hour))}),
		usItem("sin-registro", "daily", nil),
		usItem("abortado", "hourly", nil),
		usItem("desconocido", "hourly", nil),
		usItem("arranque", "array_start", nil),
	)
	jobs := []schema.Job{
		{ID: "a", JobName: "abortado", StartedAt: now.Add(-30 * time.Minute), FinishedAt: now.Add(-20 * time.Minute), Status: schema.JobKilled, Trigger: schema.TriggerUnraidUserScripts},
		{ID: "b", JobName: "desconocido", StartedAt: now.Add(-30 * time.Minute), Status: schema.JobUnknown, Trigger: schema.TriggerUnraidUserScripts},
	}
	h := fleetHost{}
	fleetApplyInventory(&h, inv, jobs, true, now)
	if h.Jobs == nil || *h.Jobs != 1 {
		t.Fatalf("attention = %v, want 1 (only the overdue script)", h.Jobs)
	}

	stale := inv
	stale.ReportedAt = now.Add(-time.Hour)
	h = fleetHost{}
	fleetApplyInventory(&h, stale, jobs, true, now)
	if h.Jobs == nil || *h.Jobs != 0 {
		t.Fatalf("attention from a stale snapshot = %v, want 0", h.Jobs)
	}
}

// Declared jobs and discovered scripts add up, whatever order the
// inventories arrive in.
func TestFleetAddsDeclaredJobsAndScripts(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	declared := schema.Inventory{Kind: schema.InventoryScheduledJob, Items: []schema.InventoryItem{{ID: "backup-db", Attrs: schema.Labels{"every_seconds": "3600", "grace_seconds": "60"}}}}
	scripts := usInventory(now, nil, usItem("atrasado", "cron", schema.Labels{"schedule": "0 2 * * *", "next_expected": now.Add(-time.Hour).Format(time.RFC3339)}))
	for _, order := range [][]schema.Inventory{{declared, scripts}, {scripts, declared}} {
		h := fleetHost{}
		for _, inv := range order {
			fleetApplyInventory(&h, inv, nil, true, now)
		}
		if h.Jobs == nil || *h.Jobs != 2 {
			t.Fatalf("attention = %v, want 2 (never-run declared job + overdue script)", h.Jobs)
		}
	}
}
