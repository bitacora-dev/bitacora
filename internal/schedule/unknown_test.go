// SPDX-License-Identifier: Apache-2.0

package schedule

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func TestLastRunNeedsAttention(t *testing.T) {
	tests := []struct {
		source  string
		status  schema.JobStatus
		trigger string
		want    bool
	}{
		{SourceDeclared, schema.JobSuccess, "", false},
		{SourceDeclared, schema.JobWarning, "", false},
		{SourceDeclared, schema.JobRunning, "", false},
		{SourceDeclared, schema.JobUnknown, schema.TriggerUnraidUserScripts, false},
		{SourceDeclared, schema.JobFailed, "", true},
		{SourceDeclared, schema.JobTimeout, "", true},
		{SourceDeclared, schema.JobKilled, "systemd-timer", true},
		{SourceUnraidUserScripts, schema.JobKilled, schema.TriggerUnraidUserScripts, false},
		// The trigger alone is not authenticated (ADR-0034 part 2): outside
		// the discovery source a killed run still counts.
		{SourceDeclared, schema.JobKilled, schema.TriggerUnraidUserScripts, true},
		{SourceSystemd, schema.JobKilled, schema.TriggerUnraidUserScripts, true},
	}
	for _, tt := range tests {
		ev := Evaluation{Source: tt.source, LastStatus: tt.status, LastTrigger: tt.trigger}
		if got := ev.LastRunNeedsAttention(); got != tt.want {
			t.Errorf("LastRunNeedsAttention(%s, %q, %q) = %t, want %t", tt.source, tt.status, tt.trigger, got, tt.want)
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
		// A declared job is not the discovery source: its killed run keeps
		// counting whatever trigger the agent put on it. An unknown result
		// never counts.
		if got, want := ev.LastRunNeedsAttention(), ev.LastStatus == schema.JobKilled; got != want {
			t.Errorf("%s: %s needs attention = %t, want %t", ev.Job, ev.LastStatus, got, want)
		}
	}
}
