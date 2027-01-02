// SPDX-License-Identifier: Apache-2.0

package schedule

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func script(id, kind string, attrs schema.Labels) schema.InventoryItem {
	a := schema.Labels{"source": "unraid_user_scripts"}
	if kind != "" {
		a["schedule_kind"] = kind
	}
	for k, v := range attrs {
		a[k] = v
	}
	return schema.InventoryItem{ID: id, Name: id, Attrs: a}
}

func ts(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func TestEvaluateUnraidUserScripts_States(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	run := func(name string, age time.Duration, status schema.JobStatus) schema.Job {
		return schema.Job{ID: name + "-run", JobName: name, StartedAt: now.Add(-age), Status: status, Trigger: schema.TriggerUnraidUserScripts}
	}
	cases := []struct {
		name    string
		item    schema.InventoryItem
		runs    []schema.Job
		stale   bool
		want    State
		overdue int64
	}{
		{name: "cron, next run ahead", item: script("a", "cron", schema.Labels{"schedule": "0 2 * * *", "next_expected": ts(now.Add(time.Hour)), "last_started_at": ts(now.Add(-23 * time.Hour))}), want: StateOnTime},
		{name: "cron, next run missed beyond the margin", item: script("a", "cron", schema.Labels{"schedule": "0 2 * * *", "next_expected": ts(now.Add(-time.Hour)), "last_started_at": ts(now.Add(-25 * time.Hour))}), want: StateOverdue, overdue: 3600},
		{name: "cron, next run just passed, within the margin", item: script("a", "cron", schema.Labels{"schedule": "0 2 * * *", "next_expected": ts(now.Add(-time.Minute)), "last_started_at": ts(now.Add(-25 * time.Hour))}), want: StateOnTime},
		{name: "cron, a start the hub knows after the expected instant", item: script("a", "cron", schema.Labels{"schedule": "0 2 * * *", "next_expected": ts(now.Add(-time.Hour))}), runs: []schema.Job{run("a", 50*time.Minute, schema.JobUnknown)}, want: StateOnTime},
		{name: "cron, never run and not yet due", item: script("a", "cron", schema.Labels{"schedule": "0 2 * * *", "next_expected": ts(now.Add(time.Hour))}), want: StateNeverRun},
		{name: "cron, never run and missed", item: script("a", "cron", schema.Labels{"schedule": "0 2 * * *", "next_expected": ts(now.Add(-time.Hour))}), want: StateOverdue, overdue: 3600},
		{name: "cron not understood: no date, no lateness", item: script("a", "cron", schema.Labels{"schedule": "0 0 L * *"}), want: StateNotEvaluated},
		{name: "cron expression withheld", item: script("a", "cron", schema.Labels{"schedule_unreadable": "true"}), want: StateNotEvaluated},
		{name: "schedule.json unreadable", item: script("a", "", schema.Labels{"schedule_unreadable": "true"}), want: StateNotEvaluated},
		{name: "daily on time", item: script("a", "daily", nil), runs: []schema.Job{run("a", 25*time.Hour, schema.JobUnknown)}, want: StateOnTime},
		{name: "daily overdue after every + grace (24h + 2h)", item: script("a", "daily", nil), runs: []schema.Job{run("a", 27*time.Hour, schema.JobUnknown)}, want: StateOverdue, overdue: 3 * 3600},
		{name: "hourly grace is one hour", item: script("a", "hourly", nil), runs: []schema.Job{run("a", 2*time.Hour+time.Second, schema.JobUnknown)}, want: StateOverdue, overdue: 3601},
		{name: "weekly grace is six hours", item: script("a", "weekly", nil), runs: []schema.Job{run("a", 7*24*time.Hour+5*time.Hour, schema.JobUnknown)}, want: StateOnTime},
		{name: "monthly is 31 days plus one", item: script("a", "monthly", nil), runs: []schema.Job{run("a", 31*24*time.Hour+23*time.Hour, schema.JobUnknown)}, want: StateOnTime},
		{name: "fixed cadence with no run known", item: script("a", "weekly", nil), want: StateNeverRun},
		{name: "fixed cadence anchored on the agent's last start", item: script("a", "daily", schema.Labels{"last_started_at": ts(now.Add(-2 * time.Hour)), "last_status": "unknown"}), want: StateOnTime},
		{name: "array start", item: script("a", "array_start", nil), want: StateEventTriggered},
		{name: "array stop", item: script("a", "array_stop", nil), want: StateEventTriggered},
		{name: "first array start", item: script("a", "first_array_start", nil), want: StateEventTriggered},
		{name: "disabled", item: script("a", "disabled", nil), want: StateTimerInactive},
		{name: "manual only", item: script("a", "manual_only", schema.Labels{"foreground_only": "true"}), want: StateTimerInactive},
		{name: "running, verified", item: script("a", "daily", schema.Labels{"running_since": ts(now.Add(-time.Minute))}), want: StateRunning},
		{name: "orphan marker is not running", item: script("a", "disabled", schema.Labels{"running_unverified": "true"}), want: StateTimerInactive},
		{name: "unreadable folder", item: script("a", "", schema.Labels{"unreadable": "true"}), want: StateNotEvaluated},
		{name: "stale inventory: no lateness computed", item: script("a", "daily", nil), runs: []schema.Job{run("a", 30*24*time.Hour, schema.JobUnknown)}, stale: true, want: StateNotEvaluated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inv := schema.Inventory{Kind: schema.InventoryUnraidUserScript, Items: []schema.InventoryItem{tc.item}}
			got := EvaluateUnraidUserScripts(inv, tc.runs, now, tc.stale)
			if len(got) != 1 {
				t.Fatalf("got %d evaluations", len(got))
			}
			ev := got[0]
			if ev.State != tc.want || ev.OverdueSeconds != tc.overdue || ev.Source != SourceUnraidUserScripts || ev.Job != "a" {
				t.Fatalf("evaluation = %+v, want state %s overdue %d", ev, tc.want, tc.overdue)
			}
			if ev.Stale != tc.stale {
				t.Fatalf("stale = %v", ev.Stale)
			}
		})
	}
}

func TestEvaluateUnraidUserScripts_CarriesTheClosedList(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	item := script("copia-fotos-nocturna", "cron", schema.Labels{
		"description": "Copia /mnt/user/fotos al disco externo", "schedule": "0 2 * * *", "next_expected": ts(now.Add(14 * time.Hour)),
		"requires_array_started": "true", "skips_during_parity": "true", "running_unverified": "true",
		"last_started_at": ts(now.Add(-10 * time.Hour)), "last_finished_at": ts(now.Add(-9 * time.Hour)), "last_status": "unknown",
	})
	item.Name = "Copia nocturna de fotos"
	ev := EvaluateUnraidUserScripts(schema.Inventory{Items: []schema.InventoryItem{item}}, nil, now, false)[0]
	if ev.Name != "Copia nocturna de fotos" || ev.Description != "Copia /mnt/user/fotos al disco externo" || ev.Schedule != "0 2 * * *" || ev.ScheduleKind != "cron" {
		t.Fatalf("evaluation = %+v", ev)
	}
	if !ev.RequiresArrayStarted || !ev.SkipsDuringParity || !ev.RunningUnverified || ev.ForegroundOnly {
		t.Fatalf("flags = %+v", ev)
	}
	if ev.LastStatus != schema.JobUnknown || ev.LastFinishedAt == nil || ev.LastTrigger != schema.TriggerUnraidUserScripts || !ev.Visible {
		t.Fatalf("last run = %+v", ev)
	}
}

// A script deleted from the plugin disappears from the inventory; its runs
// stay, shown as undeclared (not counted), never as overdue (ADR-0034
// section 2).
func TestEvaluateUnraidUserScripts_DeletedScriptRunsAreUndeclared(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	runs := []schema.Job{
		{ID: "r1", JobName: "borrado", StartedAt: now.Add(-48 * time.Hour), Status: schema.JobUnknown, Trigger: schema.TriggerUnraidUserScripts},
		{ID: "r2", JobName: "otro-trabajo", StartedAt: now.Add(-48 * time.Hour), Status: schema.JobSuccess, Trigger: "systemd-timer"},
	}
	got := EvaluateUnraidUserScripts(schema.Inventory{}, runs, now, false)
	if len(got) != 1 || got[0].Job != "borrado" || got[0].State != StateUndeclared || got[0].Source != SourceUnraidUserScripts {
		t.Fatalf("got %+v", got)
	}
}

// Owner answer 8 only holds for a run this discovery source reports: the
// trigger alone is set by the agent and is not authenticated, so a declared
// job's killed run keeps counting whatever its trigger says.
func TestLastRunNeedsAttention_ManualAbortOnlyFromTheDiscoverySource(t *testing.T) {
	discovered := Evaluation{Source: SourceUnraidUserScripts, LastStatus: schema.JobKilled, LastTrigger: schema.TriggerUnraidUserScripts}
	if discovered.LastRunNeedsAttention() {
		t.Fatal("a manual abort of a discovered script counts as a problem")
	}
	spoofed := Evaluation{Source: SourceDeclared, LastStatus: schema.JobKilled, LastTrigger: schema.TriggerUnraidUserScripts}
	if !spoofed.LastRunNeedsAttention() {
		t.Fatal("a declared job's killed run escaped attention by its trigger alone")
	}
	failed := Evaluation{Source: SourceUnraidUserScripts, LastStatus: schema.JobFailed, LastTrigger: schema.TriggerUnraidUserScripts}
	if !failed.LastRunNeedsAttention() {
		t.Fatal("failed must count")
	}
}

// NeedsAttention is the one rule the fleet counter and the panel share.
func TestNeedsAttention(t *testing.T) {
	cases := []struct {
		ev   Evaluation
		want bool
	}{
		{Evaluation{Source: SourceUnraidUserScripts, State: StateOverdue}, true},
		{Evaluation{Source: SourceUnraidUserScripts, State: StateNeverRun}, false}, // no record since boot
		{Evaluation{Source: SourceDeclared, State: StateNeverRun}, true},
		{Evaluation{Source: SourceUnraidUserScripts, State: StateNotEvaluated}, false},
		{Evaluation{Source: SourceUnraidUserScripts, State: StateEventTriggered, LastStatus: schema.JobKilled, LastTrigger: schema.TriggerUnraidUserScripts}, false},
		{Evaluation{Source: SourceUnraidUserScripts, State: StateOnTime, LastStatus: schema.JobUnknown}, false},
		{Evaluation{Source: SourceUnraidUserScripts, State: StateUndeclared, LastStatus: schema.JobFailed}, false},
		{Evaluation{Source: SourceDeclared, State: StateOnTime, LastStatus: schema.JobFailed}, true},
	}
	for i, tc := range cases {
		if got := tc.ev.NeedsAttention(); got != tc.want {
			t.Errorf("case %d (%+v): NeedsAttention = %v, want %v", i, tc.ev, got, tc.want)
		}
	}
}
