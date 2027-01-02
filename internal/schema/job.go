// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"fmt"
	"time"
)

// JobStatus is a Job's terminal (or in-progress) state (ADR-0010).
type JobStatus string

// Valid JobStatus values, per ADR-0010.
const (
	JobRunning JobStatus = "running"
	JobSuccess JobStatus = "success"
	JobWarning JobStatus = "warning"
	JobFailed  JobStatus = "failed"
	JobTimeout JobStatus = "timeout"
	JobKilled  JobStatus = "killed"
	// JobUnknown is a run that finished (no live process remains) but whose
	// result cannot be shown: the source does not record it (ADR-0034,
	// amending ADR-0010). It is terminal, it is never a success and never a
	// failure, it has no exit code, and it is the only terminal status whose
	// finished_at may be absent.
	JobUnknown JobStatus = "unknown"
)

// TriggerUnraidUserScripts is the trigger of every Job the Unraid "User
// Scripts" discovery source emits (ADR-0034, section 2).
const TriggerUnraidUserScripts = "unraid-user-scripts"

// KnownExitCode returns a pointer to code, for the Job.ExitCode of a run
// whose exit code was observed.
func KnownExitCode(code int) *int { return &code }

// IsManualAbortFromDiscovery reports whether a run with this status and
// trigger is a run aborted by hand from the Unraid plugin. Owner answer 8 of
// ADR-0034: such a run is still recorded as killed, but neither the fleet
// attention counter nor the history summary counts it as a problem.
func IsManualAbortFromDiscovery(status JobStatus, trigger string) bool {
	return status == JobKilled && trigger == TriggerUnraidUserScripts
}

func (s JobStatus) valid() bool {
	switch s {
	case JobRunning, JobSuccess, JobWarning, JobFailed, JobTimeout, JobKilled, JobUnknown:
		return true
	default:
		return false
	}
}

// Terminal reports whether the status permanently completes a Job.
func (s JobStatus) Terminal() bool {
	return s.valid() && s != JobRunning
}

// JobStats holds the extractor-populated statistics for a Job. Keys are
// canonical when an extractor recognizes them (files_transferred,
// bytes_transferred, files_deleted, files_checked, errors) and free-form
// otherwise (ADR-0010: "stats es un mapa con claves canónicas cuando existen
// y libres cuando no").
type JobStats map[string]any

// Canonical JobStats keys, populated by extractors when the underlying tool
// reports them.
const (
	StatFilesTransferred = "files_transferred"
	StatBytesTransferred = "bytes_transferred"
	StatFilesDeleted     = "files_deleted"
	StatFilesChecked     = "files_checked"
	StatErrors           = "errors"
)

// JobLogRef anchors a Job to the range of log lines its execution produced.
type JobLogRef struct {
	BlockID string `json:"block_id"`
	From    int    `json:"from"`
	To      int    `json:"to"`
}

// JobOutputLine is one ordered line emitted while a Job is running. Sequence
// is assigned by the producer and makes polling lossless across retries.
type JobOutputLine struct {
	JobID    string    `json:"job_id"`
	Sequence int64     `json:"sequence"`
	TS       time.Time `json:"ts"`
	Stream   string    `json:"stream"`
	Message  string    `json:"message"`
}

func (l JobOutputLine) Validate() error {
	if l.JobID == "" {
		return fmt.Errorf("job output: job_id is required")
	}
	if l.Sequence < 1 {
		return fmt.Errorf("job output for %q: sequence must be positive", l.JobID)
	}
	if l.TS.IsZero() {
		return fmt.Errorf("job output for %q: ts is required", l.JobID)
	}
	return nil
}

// Job is the canonical model for anything periodic: backups, syncs, scrubs,
// updates (ADR-0010). One model, one view, one alerting path for all of it.
//
// FinishedAt is the zero instant while the Job runs and, for JobUnknown
// only, when the end was not observed; it is then absent from the JSON.
// ExitCode is nil when no exit code was observed (always for JobUnknown); a
// nil exit code is absent from the JSON and is never read as 0 (ADR-0034).
type Job struct {
	ID         string    `json:"id"`
	JobName    string    `json:"job_name"`
	HostID     string    `json:"host_id"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
	// FinishedAtApproximate marks a FinishedAt that is an estimate (for
	// example a log file's modification time), not an observed end.
	FinishedAtApproximate bool        `json:"finished_at_approximate,omitempty"`
	DurationSecond        float64     `json:"duration_seconds,omitempty"`
	Status                JobStatus   `json:"status"`
	ExitCode              *int        `json:"exit_code,omitempty"`
	Signal                string      `json:"signal,omitempty"`
	Stats                 JobStats    `json:"stats,omitempty"`
	PeerHostID            string      `json:"peer_host_id,omitempty"`
	Trigger               string      `json:"trigger,omitempty"`
	NextExpected          time.Time   `json:"next_expected,omitempty"`
	LogRefs               []JobLogRef `json:"log_refs,omitempty"`
	Schema                int         `json:"schema"`
}

// Validate enforces the ADR-0010 required fields and conventions.
// ValidateForIngest is Validate plus what the hub enforces on an untrusted
// agent's Job as of now on the hub's clock: a run of the Unraid User
// Scripts source may not start more than UserScriptMaxStartAhead after now
// (ADR-0034; a start years ahead would stop the script from ever being
// judged late). Other sources keep Validate's rules.
func (j Job) ValidateForIngest(now time.Time) error {
	if err := j.Validate(); err != nil {
		return err
	}
	if j.Trigger == TriggerUnraidUserScripts && j.StartedAt.After(now.Add(UserScriptMaxStartAhead)) {
		return fmt.Errorf("job %q: started_at is more than %s after the hub clock", j.ID, UserScriptMaxStartAhead)
	}
	return nil
}

func (j Job) Validate() error {
	if j.ID == "" {
		return fmt.Errorf("job: id is required")
	}
	if j.JobName == "" {
		return fmt.Errorf("job %q: job_name is required", j.ID)
	}
	if err := ValidateHostID(j.HostID); err != nil {
		return fmt.Errorf("job %q: %w", j.ID, err)
	}
	if j.PeerHostID != "" {
		if err := ValidateHostID(j.PeerHostID); err != nil {
			return fmt.Errorf("job %q: peer_host_id: %w", j.ID, err)
		}
	}
	if j.StartedAt.IsZero() {
		return fmt.Errorf("job %q: started_at is required", j.ID)
	}
	if !j.Status.valid() {
		return fmt.Errorf("job %q: invalid status %q", j.ID, j.Status)
	}
	if j.Status == JobRunning && !j.FinishedAt.IsZero() {
		return fmt.Errorf("job %q: running job cannot have finished_at", j.ID)
	}
	if j.Status.Terminal() {
		if j.FinishedAt.IsZero() && j.Status != JobUnknown {
			return fmt.Errorf("job %q: terminal job requires finished_at", j.ID)
		}
		if !j.FinishedAt.IsZero() && j.FinishedAt.Before(j.StartedAt) {
			return fmt.Errorf("job %q: finished_at precedes started_at", j.ID)
		}
	}
	if j.Status == JobUnknown && j.FinishedAt.IsZero() && j.DurationSecond != 0 {
		return fmt.Errorf("job %q: a job without finished_at cannot have a duration", j.ID)
	}
	if j.Status == JobUnknown && j.ExitCode != nil {
		return fmt.Errorf("job %q: a job with an unknown result cannot have an exit code", j.ID)
	}
	if j.FinishedAtApproximate && j.FinishedAt.IsZero() {
		return fmt.Errorf("job %q: finished_at_approximate requires finished_at", j.ID)
	}
	if j.Schema < 1 {
		return fmt.Errorf("job %q: schema must be >= 1", j.ID)
	}
	return nil
}
