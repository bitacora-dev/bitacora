// SPDX-License-Identifier: Apache-2.0

package schedule

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

var t0 = time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC)

func run(id, name string, started time.Time, status schema.JobStatus) schema.Job {
	return schema.Job{ID: id, JobName: name, HostID: "h", StartedAt: started, Status: status}
}

func TestEvaluate(t *testing.T) {
	decl := []Declaration{{Job: "backup", Every: 24 * time.Hour, Grace: 6 * time.Hour}}
	limit := t0.Add(30 * time.Hour) // last + every + grace

	tests := []struct {
		name        string
		runs        []schema.Job
		now         time.Time
		wantState   State
		wantStatus  schema.JobStatus
		wantOverdue int64
	}{
		{"on time", []schema.Job{run("1", "backup", t0, schema.JobSuccess)}, t0.Add(25 * time.Hour), StateOnTime, schema.JobSuccess, 0},
		{"exactly at the boundary is still on time", []schema.Job{run("1", "backup", t0, schema.JobSuccess)}, limit, StateOnTime, schema.JobSuccess, 0},
		{"one second past the boundary is overdue", []schema.Job{run("1", "backup", t0, schema.JobSuccess)}, limit.Add(time.Second), StateOverdue, schema.JobSuccess, 6*3600 + 1},
		{"overdue age is measured from last+every", []schema.Job{run("1", "backup", t0, schema.JobSuccess)}, t0.Add(24*time.Hour + 5*24*time.Hour), StateOverdue, schema.JobSuccess, 5 * 24 * 3600},
		{"never run", nil, t0, StateNeverRun, "", 0},
		{"last failed and on time", []schema.Job{run("1", "backup", t0, schema.JobFailed)}, t0.Add(time.Hour), StateOnTime, schema.JobFailed, 0},
		{"last failed and overdue", []schema.Job{run("1", "backup", t0, schema.JobFailed)}, t0.Add(48 * time.Hour), StateOverdue, schema.JobFailed, 24 * 3600},
		{"reference is the newest started_at of any status", []schema.Job{
			run("1", "backup", t0, schema.JobSuccess),
			run("2", "backup", t0.Add(24*time.Hour), schema.JobFailed),
			run("3", "other", t0.Add(40*time.Hour), schema.JobSuccess),
		}, t0.Add(25 * time.Hour), StateOnTime, schema.JobFailed, 0},
		{"a running run counts as a known run", []schema.Job{run("1", "backup", t0, schema.JobRunning)}, t0.Add(time.Hour), StateOnTime, schema.JobRunning, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(decl, tc.runs, tc.now)
			var ev Evaluation
			for _, e := range got {
				if e.Job == "backup" {
					ev = e
				}
			}
			if ev.State != tc.wantState || ev.LastStatus != tc.wantStatus || ev.OverdueSeconds != tc.wantOverdue {
				t.Fatalf("got state=%s status=%s overdue=%d; want %s %s %d", ev.State, ev.LastStatus, ev.OverdueSeconds, tc.wantState, tc.wantStatus, tc.wantOverdue)
			}
			if tc.wantState == StateNeverRun && (ev.LastStartedAt != nil || ev.NextExpectedAt != nil) {
				t.Fatalf("never run must carry no instants: %+v", ev)
			}
			if tc.wantState != StateNeverRun && (ev.NextExpectedAt == nil || ev.LastStartedAt == nil) {
				t.Fatalf("missing instants: %+v", ev)
			}
		})
	}
}

func TestEvaluateNextExpectedIsLastPlusEvery(t *testing.T) {
	got := Evaluate([]Declaration{{Job: "backup", Every: 24 * time.Hour, Grace: time.Hour}}, []schema.Job{run("1", "backup", t0, schema.JobSuccess)}, t0)
	if want := t0.Add(24 * time.Hour); !got[0].NextExpectedAt.Equal(want) {
		t.Fatalf("next expected = %v, want %v", got[0].NextExpectedAt, want)
	}
}

func TestEvaluateRunsWithoutDeclarationClaimNothing(t *testing.T) {
	got := Evaluate(nil, []schema.Job{run("1", "adhoc", t0, schema.JobSuccess)}, t0.Add(1000*time.Hour))
	if len(got) != 1 || got[0].State != StateUndeclared || got[0].OverdueSeconds != 0 || got[0].NextExpectedAt != nil {
		t.Fatalf("undeclared job must claim neither on time nor overdue: %+v", got)
	}
}

func TestEvaluateOrdersWhatNeedsAttentionFirst(t *testing.T) {
	decl := []Declaration{
		{Job: "ok", Every: time.Hour, Grace: time.Hour},
		{Job: "never", Every: time.Hour, Grace: time.Hour},
		{Job: "late-a", Every: time.Hour, Grace: time.Minute},
		{Job: "late-b", Every: time.Hour, Grace: time.Minute},
	}
	now := t0.Add(10 * time.Hour)
	runs := []schema.Job{
		run("1", "ok", now.Add(-time.Minute), schema.JobSuccess),
		run("2", "late-a", t0, schema.JobSuccess),
		run("3", "late-b", t0.Add(5*time.Hour), schema.JobSuccess),
		run("4", "zzz", t0, schema.JobSuccess),
	}
	var order []string
	for _, e := range Evaluate(decl, runs, now) {
		order = append(order, e.Job)
	}
	want := []string{"late-a", "late-b", "never", "ok", "zzz"}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("order = %v, want %v", order, want)
		}
	}
}

func TestInventoryRoundTrip(t *testing.T) {
	d := Declaration{Job: "backup", Every: 24 * time.Hour, Grace: 6 * time.Hour}
	got := FromInventory(schema.Inventory{Items: []schema.InventoryItem{
		d.Item(),
		{ID: "bad", Attrs: schema.Labels{AttrEverySeconds: "0", AttrGraceSeconds: "5"}},
		{ID: "junk", Attrs: schema.Labels{}},
	}})
	if len(got) != 1 || got[0] != d {
		t.Fatalf("round trip = %+v", got)
	}
}
