// SPDX-License-Identifier: Apache-2.0

package schedule

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func TestLastRunNeedsAttention(t *testing.T) {
	tests := []struct {
		status  schema.JobStatus
		trigger string
		want    bool
	}{
		{schema.JobSuccess, "", false},
		{schema.JobWarning, "", false},
		{schema.JobRunning, "", false},
		{schema.JobUnknown, schema.TriggerUnraidUserScripts, false},
		{schema.JobFailed, "", true},
		{schema.JobTimeout, "", true},
		{schema.JobKilled, "systemd-timer", true},
		{schema.JobKilled, schema.TriggerUnraidUserScripts, false},
	}
	for _, tt := range tests {
		ev := Evaluation{LastStatus: tt.status, LastTrigger: tt.trigger}
		if got := ev.LastRunNeedsAttention(); got != tt.want {
			t.Errorf("LastRunNeedsAttention(%q, %q) = %t, want %t", tt.status, tt.trigger, got, tt.want)
		}
	}
}

func TestEvaluateCarriesTheLastRunsTrigger(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	runs := []schema.Job{
		{ID: "a", JobName: "copia-fotos-nocturna", StartedAt: now.Add(-time.Hour), Status: schema.JobKilled, Trigger: schema.TriggerUnraidUserScripts},
		{ID: "b", JobName: "manual", StartedAt: now.Add(-time.Hour), Status: schema.JobUnknown, Trigger: schema.TriggerUnraidUserScripts},
	}
	evs := Evaluate([]Declaration{{Job: "copia-fotos-nocturna", Every: 24 * time.Hour, Grace: 2 * time.Hour}}, runs, now)
	if len(evs) != 2 {
		t.Fatalf("evaluations = %+v", evs)
	}
	for _, ev := range evs {
		if ev.LastTrigger != schema.TriggerUnraidUserScripts {
			t.Errorf("%s: LastTrigger = %q", ev.Job, ev.LastTrigger)
		}
		if ev.LastRunNeedsAttention() {
			t.Errorf("%s: %s from the Unraid plugin must not need attention", ev.Job, ev.LastStatus)
		}
	}
}
