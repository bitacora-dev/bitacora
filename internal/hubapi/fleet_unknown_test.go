package hubapi

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// The fleet attention counter for scheduled jobs (ADR-0030) judged against
// the last run's status (ADR-0034): unknown is neither a success nor a
// problem, and a run aborted by hand from the Unraid plugin (owner answer 8)
// is killed but not a problem — only when the job comes from that discovery
// source (TestFleetCountsUnraidUserScripts). Here the job is a declared one:
// its runs carry the plugin's trigger, which the agent sets and the hub
// cannot authenticate, so a killed run still counts.
func TestFleetScheduledAttentionForUnknownAndManualAborts(t *testing.T) {
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	inv := schema.Inventory{Kind: schema.InventoryScheduledJob, Items: []schema.InventoryItem{{ID: "copia-fotos-nocturna", Attrs: schema.Labels{"every_seconds": "86400", "grace_seconds": "7200"}}}}
	run := func(status schema.JobStatus, trigger string) schema.Job {
		return schema.Job{ID: "run", JobName: "copia-fotos-nocturna", StartedAt: now.Add(-time.Hour), FinishedAt: now.Add(-50 * time.Minute), Status: status, Trigger: trigger}
	}
	tests := []struct {
		name string
		job  schema.Job
		want int
	}{
		{"unknown result is not a problem", run(schema.JobUnknown, schema.TriggerUnraidUserScripts), 0},
		{"unknown without an end is not a problem", func() schema.Job {
			j := run(schema.JobUnknown, schema.TriggerUnraidUserScripts)
			j.FinishedAt = time.Time{}
			return j
		}(), 0},
		{"a declared job cannot claim the plugin's manual-abort exception", run(schema.JobKilled, schema.TriggerUnraidUserScripts), 1},
		{"killed from any other source is still a problem", run(schema.JobKilled, "systemd-timer"), 1},
		{"killed without a trigger is still a problem", run(schema.JobKilled, ""), 1},
		{"failed from the Unraid plugin is still a problem", run(schema.JobFailed, schema.TriggerUnraidUserScripts), 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := fleetHost{}
			fleetApplyInventory(&h, inv, []schema.Job{tt.job}, true, now)
			if h.Jobs == nil || *h.Jobs != tt.want {
				t.Fatalf("scheduled attention = %v, want %d", h.Jobs, tt.want)
			}
		})
	}
}
