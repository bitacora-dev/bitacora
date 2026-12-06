package schedule

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func TestEvaluateSystemd(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name, active, unitState, serviceState, next, start, want string
		missing                                                  bool
	}{
		{"future", "active", "enabled", "inactive", now.Add(time.Hour).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), "on_time", false},
		{"running", "active", "enabled", "active", now.Add(-time.Hour).Format(time.RFC3339), now.Add(-time.Minute).Format(time.RFC3339), "running", false},
		{"overdue", "active", "enabled", "inactive", now.Add(-10 * time.Minute).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339), "overdue", false},
		{"never", "active", "enabled", "inactive", now.Add(time.Hour).Format(time.RFC3339), "", "never_run", false},
		{"inactive", "inactive", "enabled", "inactive", "", "", "timer_inactive", false},
		{"disabled", "active", "disabled", "inactive", "", "", "timer_inactive", false},
		{"missing service", "active", "enabled", "", "", "", "timer_inactive", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timers := []schema.InventoryItem{{ID: "backup.timer", Attrs: schema.Labels{"unit": "backup.service", "active_state": tt.active, "unit_file_state": tt.unitState, "next_elapse": tt.next, "calendar": "daily"}}}
			var services []schema.InventoryItem
			if !tt.missing {
				services = []schema.InventoryItem{{ID: "backup.service", Attrs: schema.Labels{"active_state": tt.serviceState, "exec_main_start": tt.start}}}
			}
			got := EvaluateSystemd([]Declaration{{Job: "backup", Every: time.Hour}}, nil, timers, services, now)
			if len(got) != 1 || string(got[0].State) != tt.want || got[0].Source != "systemd" {
				t.Fatalf("got %+v", got)
			}
			if tt.want == "running" && got[0].RunningSince == nil {
				t.Fatal("missing running_since")
			}
		})
	}
}

func TestSystemdPrecedenceAndMargin(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name                 string
		next, trigger, start time.Time
		want                 State
	}{
		{"margin boundary", now.Add(-TimerLateMargin), time.Time{}, now.Add(-time.Hour), StateOnTime},
		{"beyond margin", now.Add(-TimerLateMargin - time.Second), time.Time{}, now.Add(-time.Hour), StateOverdue},
		{"already triggered", now.Add(-time.Hour), now.Add(-time.Minute), now.Add(-time.Hour), StateOnTime},
		{"service started", now.Add(-time.Hour), time.Time{}, now.Add(-time.Minute), StateOnTime},
	}
	stamp := func(v time.Time) string {
		if v.IsZero() {
			return ""
		}
		return v.Format(time.RFC3339)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timers := []schema.InventoryItem{{ID: "backup.timer", Attrs: schema.Labels{"unit": "backup.service", "active_state": "active", "next_elapse": stamp(tt.next), "last_trigger": stamp(tt.trigger)}}}
			services := []schema.InventoryItem{{ID: "backup.service", Attrs: schema.Labels{"active_state": "inactive", "exec_main_start": stamp(tt.start)}}}
			got := EvaluateSystemd([]Declaration{{Job: "backup", Every: time.Second}}, nil, timers, services, now)
			if len(got) != 1 || got[0].Source != "systemd" || got[0].State != tt.want {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestSystemdRunningStartAndMatchingJob(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	start := now.Add(-time.Hour)
	activating := now.Add(-time.Minute)
	timers := []schema.InventoryItem{{ID: "backup.timer", Attrs: schema.Labels{"unit": "backup.service", "active_state": "active"}}}
	services := []schema.InventoryItem{{ID: "backup.service", Attrs: schema.Labels{"active_state": "activating", "exec_main_start": start.Format(time.RFC3339), "active_since": activating.Format(time.RFC3339)}}}
	runs := []schema.Job{{JobName: "backup", StartedAt: start, Status: schema.JobFailed}}
	got := EvaluateSystemd(nil, runs, timers, services, now)
	if len(got) != 1 || got[0].LastStatus != schema.JobFailed || got[0].RunningSince == nil || !got[0].RunningSince.Equal(activating) {
		t.Fatalf("got %+v", got)
	}
}
