package schedule

import (
	"strings"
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
			got := EvaluateSystemd(nil, nil, timers, services, now)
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

// A declaration always wins over a hidden or vendor timer: it keeps its
// cadence and grace, and a run older than last + every + grace is overdue
// even when the timer says the next elapse is in the future.
func TestSystemdDeclaredKeepsCadence(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	stamp := func(v time.Time) string { return v.Format(time.RFC3339) }
	day := 24 * time.Hour
	tests := []struct {
		name        string
		start       time.Time
		next        time.Time
		service     string
		runs        []schema.Job
		want        State
		wantOverdue int64
	}{
		{"declared overdue, timer in the future", now.Add(-3 * day), now.Add(time.Hour), "inactive", nil, StateOverdue, int64(2 * day / time.Second)},
		{"service start satisfies a declaration with no Job", now.Add(-time.Hour), now.Add(time.Hour), "inactive", nil, StateOnTime, 0},
		{"Job run newer than service start", now.Add(-3 * day), now.Add(time.Hour), "inactive", []schema.Job{{JobName: "logrotate", StartedAt: now.Add(-time.Hour), Status: schema.JobSuccess}}, StateOnTime, 0},
		{"running wins over declared overdue", now.Add(-3 * day), now.Add(time.Hour), "active", nil, StateRunning, 0},
		{"timer overdue longer than declaration", now.Add(-3 * day), now.Add(-3*day + time.Hour), "inactive", nil, StateOverdue, int64((3*day - time.Hour) / time.Second)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timers := []schema.InventoryItem{{ID: "logrotate.timer", Attrs: schema.Labels{"unit": "logrotate.service", "origin": "vendor", "active_state": "active", "unit_file_state": "static", "next_elapse": stamp(tt.next), "calendar": "daily"}}}
			services := []schema.InventoryItem{{ID: "logrotate.service", Attrs: schema.Labels{"active_state": tt.service, "exec_main_start": stamp(tt.start)}}}
			got := EvaluateSystemd([]Declaration{{Job: "logrotate", Every: day, Grace: time.Hour}}, tt.runs, timers, services, now)
			if len(got) != 1 {
				t.Fatalf("got %+v", got)
			}
			e := got[0]
			if e.State != tt.want || e.Source != SourceSystemd || e.EverySeconds != int64(day/time.Second) || e.GraceSeconds != 3600 || e.Schedule != "daily" || e.OverdueSeconds != tt.wantOverdue {
				t.Fatalf("got %+v", e)
			}
		})
	}
}

func TestSystemdMergedOrder(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	stamp := func(v time.Time) string { return v.Format(time.RFC3339) }
	declared := []Declaration{
		{Job: "declared-on-time", Every: time.Hour},
		{Job: "declared-never", Every: time.Hour},
	}
	runs := []schema.Job{{JobName: "declared-on-time", StartedAt: now.Add(-time.Minute)}, {JobName: "manual", StartedAt: now.Add(-time.Minute)}}
	timer := func(name, active, next, trigger string) schema.InventoryItem {
		return schema.InventoryItem{ID: name + ".timer", Attrs: schema.Labels{"unit": name + ".service", "active_state": active, "next_elapse": next, "last_trigger": trigger}}
	}
	timers := []schema.InventoryItem{
		timer("sys-on-time", "active", stamp(now.Add(time.Hour)), stamp(now.Add(-time.Hour))),
		timer("sys-never", "active", stamp(now.Add(time.Hour)), ""),
		timer("sys-overdue", "active", stamp(now.Add(-time.Hour)), ""),
		timer("sys-inactive", "inactive", "", ""),
		timer("sys-running", "active", stamp(now.Add(time.Hour)), ""),
	}
	svc := func(name, state string) schema.InventoryItem {
		return schema.InventoryItem{ID: name + ".service", Attrs: schema.Labels{"active_state": state}}
	}
	services := []schema.InventoryItem{svc("sys-on-time", "inactive"), svc("sys-never", "inactive"), svc("sys-overdue", "inactive"), svc("sys-inactive", "inactive"), svc("sys-running", "active")}
	got := EvaluateSystemd(declared, runs, timers, services, now)
	var names []string
	for _, e := range got {
		names = append(names, e.Job)
	}
	want := []string{"sys-overdue", "declared-never", "sys-never", "sys-inactive", "sys-running", "declared-on-time", "sys-on-time", "manual"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("order %v, want %v", names, want)
	}
}

func TestSystemdLastResult(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name, result, start string
		want                schema.JobStatus
	}{
		{"failed", "exit-code", now.Add(-time.Hour).Format(time.RFC3339), schema.JobFailed},
		{"success", "success", now.Add(-time.Hour).Format(time.RFC3339), schema.JobSuccess},
		{"never", "success", "", ""},
		{"start limit hit before any process", "start-limit-hit", "", schema.JobFailed},
		{"resources before any process", "resources", "", schema.JobFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			timers := []schema.InventoryItem{{ID: "backup.timer", Attrs: schema.Labels{"unit": "backup.service", "active_state": "active", "next_elapse": now.Add(time.Hour).Format(time.RFC3339)}}}
			services := []schema.InventoryItem{{ID: "backup.service", Attrs: schema.Labels{"result": tt.result, "exec_main_start": tt.start, "exec_main_status": "3"}}}
			got := EvaluateSystemd(nil, nil, timers, services, now)
			if len(got) != 1 || got[0].LastStatus != tt.want {
				t.Fatalf("got %+v, want status %q", got, tt.want)
			}
			if tt.name == "failed" && (got[0].LastResult != "exit-code" || got[0].LastExitStatus == nil || *got[0].LastExitStatus != 3) {
				t.Fatalf("missing failure details: %+v", got[0])
			}
			if tt.start == "" && (got[0].LastStartedAt != nil || got[0].LastResult != tt.result) {
				t.Fatalf("a failure without a start must keep its raw result and no start time: %+v", got[0])
			}
			if tt.want == schema.JobFailed && tt.start == "" && got[0].State == StateNeverRun {
				t.Fatalf("a failed activation is not never_run: %+v", got[0])
			}
		})
	}
}

// A failed run needs attention: it sorts right after overdue jobs and before
// never run, timer inactive, running and on time, including a failure that
// never started a process.
func TestFailedSystemdOrder(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	stamp := func(v time.Time) string { return v.Format(time.RFC3339) }
	start := stamp(now.Add(-time.Hour))
	timer := func(name, active, next, trigger string) schema.InventoryItem {
		return schema.InventoryItem{ID: name + ".timer", Attrs: schema.Labels{"unit": name + ".service", "active_state": active, "next_elapse": next, "last_trigger": trigger}}
	}
	svc := func(name, state, result, start string) schema.InventoryItem {
		return schema.InventoryItem{ID: name + ".service", Attrs: schema.Labels{"active_state": state, "result": result, "exec_main_start": start}}
	}
	timers := []schema.InventoryItem{
		timer("a-on-time", "active", stamp(now.Add(time.Hour)), start),
		timer("b-running", "active", stamp(now.Add(time.Hour)), ""),
		timer("c-inactive", "inactive", "", ""),
		timer("d-never", "active", stamp(now.Add(time.Hour)), ""),
		timer("e-failed-exit", "active", stamp(now.Add(time.Hour)), start),
		timer("f-failed-no-start", "active", stamp(now.Add(time.Hour)), start),
		timer("g-failed-untriggered", "active", stamp(now.Add(time.Hour)), ""),
		timer("z-overdue", "active", stamp(now.Add(-time.Hour)), ""),
	}
	services := []schema.InventoryItem{
		svc("a-on-time", "inactive", "success", start),
		svc("b-running", "active", "success", start),
		svc("c-inactive", "inactive", "", ""),
		svc("d-never", "inactive", "success", ""),
		svc("e-failed-exit", "inactive", "exit-code", start),
		svc("f-failed-no-start", "failed", "start-limit-hit", ""),
		svc("g-failed-untriggered", "failed", "resources", ""),
		svc("z-overdue", "inactive", "", ""),
	}
	got := EvaluateSystemd(nil, nil, timers, services, now)
	var names []string
	for _, e := range got {
		names = append(names, e.Job+":"+string(e.State)+":"+string(e.LastStatus))
	}
	want := []string{
		"z-overdue:overdue:",
		"e-failed-exit:on_time:failed",
		"f-failed-no-start:on_time:failed",
		"g-failed-untriggered:on_time:failed",
		"d-never:never_run:",
		"c-inactive:timer_inactive:",
		"b-running:running:success",
		"a-on-time:on_time:success",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("order\n got %v\nwant %v", names, want)
	}
}

// A failure before any process started is the latest activation: an older Job
// neither hides it nor lends it a start time, but still anchors the declared
// cadence.
func TestFailedWithoutStartKeepsFailure(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	timers := []schema.InventoryItem{{ID: "backup.timer", Attrs: schema.Labels{"unit": "backup.service", "active_state": "active", "next_elapse": now.Add(time.Hour).Format(time.RFC3339), "last_trigger": now.Add(-time.Minute).Format(time.RFC3339)}}}
	services := []schema.InventoryItem{{ID: "backup.service", Attrs: schema.Labels{"active_state": "failed", "result": "start-limit-hit"}}}
	runs := []schema.Job{{JobName: "backup", StartedAt: now.Add(-3 * time.Hour), Status: schema.JobSuccess}}
	for _, declared := range [][]Declaration{nil, {{Job: "backup", Every: time.Hour}}} {
		got := EvaluateSystemd(declared, runs, timers, services, now)
		if len(got) != 1 || got[0].LastStatus != schema.JobFailed || got[0].LastStartedAt != nil || got[0].LastResult != "start-limit-hit" {
			t.Fatalf("declared=%v: got %+v", declared != nil, got)
		}
		if declared != nil && got[0].State != StateOverdue {
			t.Fatalf("the declared cadence must still be anchored on the last Job: %+v", got[0])
		}
	}
}

func TestDeclaredJobStatusOverridesSystemdResult(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	timers := []schema.InventoryItem{{ID: "backup.timer", Attrs: schema.Labels{"unit": "backup.service", "active_state": "active"}}}
	services := []schema.InventoryItem{{ID: "backup.service", Attrs: schema.Labels{"result": "exit-code", "exec_main_start": now.Add(-time.Hour).Format(time.RFC3339)}}}
	runs := []schema.Job{{JobName: "backup", StartedAt: now.Add(-2 * time.Hour), Status: schema.JobSuccess}}
	got := EvaluateSystemd([]Declaration{{Job: "backup", Every: 24 * time.Hour}}, runs, timers, services, now)
	if len(got) != 1 || got[0].LastStatus != schema.JobSuccess {
		t.Fatalf("got %+v", got)
	}
}

func TestSystemdRejectsInvalidNextElapse(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	for _, value := range []string{"", "0", "1970-01-01T00:00:00Z", "1999-12-31T23:59:59Z"} {
		t.Run(value, func(t *testing.T) {
			timers := []schema.InventoryItem{{ID: "lunar.timer", Attrs: schema.Labels{"unit": "lunar.service", "active_state": "active", "unit_file_state": "enabled", "next_elapse": value}}}
			services := []schema.InventoryItem{{ID: "lunar.service", Attrs: schema.Labels{"active_state": "active"}}}
			got := EvaluateSystemd(nil, nil, timers, services, now)
			if len(got) != 1 || got[0].NextExpectedAt != nil {
				t.Fatalf("invalid next elapse %q: %+v", value, got)
			}
		})
	}
}
