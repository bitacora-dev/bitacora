// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// unknownJob is a run whose end was observed but whose result was not
// (ADR-0034, amendment to ADR-0010): terminal, no exit code.
func unknownJob() Job {
	j := validJob()
	j.Status = JobUnknown
	j.ExitCode = nil
	j.Trigger = TriggerUnraidUserScripts
	return j
}

func TestJobUnknown_IsTerminalAndValid(t *testing.T) {
	if !JobUnknown.Terminal() {
		t.Fatal("unknown must be terminal: without a live process the run will not change")
	}
	if !JobUnknown.valid() {
		t.Fatal("unknown must be a valid status")
	}
	if JobUnknown == JobSuccess {
		t.Fatal("unknown must never be success")
	}
}

func TestJobUnknown_Validate(t *testing.T) {
	tests := []struct {
		name string
		job  Job
		want bool
	}{
		{"unknown with finish and no exit code", unknownJob(), true},
		{"unknown without finish", func() Job { j := unknownJob(); j.FinishedAt = time.Time{}; return j }(), true},
		{"unknown finish before start", func() Job { j := unknownJob(); j.FinishedAt = j.StartedAt.Add(-time.Second); return j }(), false},
		{"unknown with an exit code", func() Job { j := unknownJob(); j.ExitCode = KnownExitCode(0); return j }(), false},
		{"other terminal still requires finish", func() Job { j := validJob(); j.Status = JobKilled; j.FinishedAt = time.Time{}; return j }(), false},
		{"killed without exit code", func() Job { j := validJob(); j.Status = JobKilled; j.ExitCode = nil; return j }(), true},
		{"approximate finish", func() Job { j := validJob(); j.Status = JobKilled; j.FinishedAtApproximate = true; return j }(), true},
		{"unknown without finish but a duration", func() Job { j := unknownJob(); j.FinishedAt = time.Time{}; j.DurationSecond = 5; return j }(), false},
		{"approximate without finish", func() Job { j := unknownJob(); j.FinishedAt = time.Time{}; j.FinishedAtApproximate = true; return j }(), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.job.Validate()
			if (err == nil) != tt.want {
				t.Fatalf("Validate() error = %v, want valid=%t", err, tt.want)
			}
		})
	}
}

// The JSON of a Job is the contract the hub API serves and the discovery
// source of ADR-0034 writes: a missing end time and a missing exit code are
// absent, never the zero instant and never 0.
func TestJobUnknown_JSONKeepsAbsence(t *testing.T) {
	j := unknownJob()
	j.FinishedAt = time.Time{}
	raw, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"exit_code"`, `"finished_at"`, `"duration_seconds"`, `"finished_at_approximate"`} {
		if strings.Contains(string(raw), field) {
			t.Fatalf("%s must be absent from %s", field, raw)
		}
	}
	if !strings.Contains(string(raw), `"status":"unknown"`) {
		t.Fatalf("status missing from %s", raw)
	}
	var back Job
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.ExitCode != nil || !back.FinishedAt.IsZero() || back.Status != JobUnknown {
		t.Fatalf("round trip lost absence: %+v", back)
	}
}

func TestJob_JSONKeepsAZeroExitCode(t *testing.T) {
	j := validJob()
	j.ExitCode = KnownExitCode(0)
	raw, err := json.Marshal(j)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"exit_code":0`) {
		t.Fatalf("a known zero exit code must be sent: %s", raw)
	}
	var back Job
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatal(err)
	}
	if back.ExitCode == nil || *back.ExitCode != 0 {
		t.Fatalf("exit code = %v, want 0", back.ExitCode)
	}
}

// Owner answer 8 of ADR-0034: a run aborted from the Unraid plugin is killed,
// but it is not a problem for the attention counters.
func TestIsManualAbortFromDiscovery(t *testing.T) {
	tests := []struct {
		status  JobStatus
		trigger string
		want    bool
	}{
		{JobKilled, TriggerUnraidUserScripts, true},
		{JobKilled, "systemd-timer", false},
		{JobKilled, "", false},
		{JobFailed, TriggerUnraidUserScripts, false},
		{JobUnknown, TriggerUnraidUserScripts, false},
	}
	for _, tt := range tests {
		if got := IsManualAbortFromDiscovery(tt.status, tt.trigger); got != tt.want {
			t.Errorf("IsManualAbortFromDiscovery(%q, %q) = %t, want %t", tt.status, tt.trigger, got, tt.want)
		}
	}
}
