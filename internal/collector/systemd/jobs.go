package systemd

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"syscall"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// JobTrigger is the ADR-0010 trigger of every Job this collector emits.
const JobTrigger = "systemd-timer"

// waitid(2) si_code values systemd reports as ExecMainCode.
const (
	cldExited = 1
	cldKilled = 2
	cldDumped = 3
)

// jobID derives a Job ID that is the same every time the same invocation is
// seen, on any agent run: re-emitting it (a lost cursor, a crash between the
// buffer append and the cursor write) is absorbed by the hub's
// insert-if-absent instead of becoming a second run.
func jobID(hostID, unit, invocation string) string {
	sum := sha256.Sum256([]byte(hostID + "\x00" + unit + "\x00" + invocation))
	return "systemd-" + hex.EncodeToString(sum[:16])
}

// finishedInvocation reports whether the service's current InvocationID is
// an invocation that has ended. A unit that never ran has no InvocationID;
// one that is starting, running or stopping is not finished yet. A oneshot
// with RemainAfterExit stays "active/exited" once its main process is done.
func finishedInvocation(row Unit, u unitProps, s serviceProps) bool {
	if u.InvocationID == "" {
		return false
	}
	switch row.ActiveState {
	case "inactive", "failed":
	case "active":
		if row.SubState != "exited" {
			return false
		}
	default: // activating, deactivating, reloading, maintenance, refreshing
		return false
	}
	_, finished := invocationSpan(row, u, s)
	return !finished.IsZero()
}

// mainBelongsToInvocation tells whether the ExecMain* timestamps describe the
// current (finished) invocation. They are only reset when a main process
// starts, so an invocation that failed before reaching it (an ExecStartPre=
// failure, a missing binary caught early) still carries the previous run's
// values.
//
// The comparison is on the exit, not the start: systemd stamps
// ExecMainStartTimestamp at fork time, a few hundred microseconds BEFORE the
// unit records InactiveExitTimestamp (observed on systemd 255: .979258 vs
// .979725), so a start-based check rejects every normal run. A previous
// run's main process, on the other hand, always exited before that run went
// inactive, hence before the current invocation left inactive.
func mainBelongsToInvocation(u unitProps, s serviceProps) bool {
	return s.ExecMainStart != 0 && s.ExecMainExit > u.InactiveExit
}

// invocationSpan returns when the current invocation started and finished,
// from the main process when it belongs to this invocation and from the
// unit's own state transitions otherwise.
func invocationSpan(row Unit, u unitProps, s serviceProps) (started, finished time.Time) {
	if mainBelongsToInvocation(u, s) {
		started = usecTime(s.ExecMainStart)
		finished = usecTime(s.ExecMainExit)
		return started, finished
	}
	started = usecTime(u.InactiveExit)
	if row.ActiveState == "inactive" || row.ActiveState == "failed" {
		if u.InactiveEnter >= u.InactiveExit {
			finished = usecTime(u.InactiveEnter)
		}
	}
	return started, finished
}

// buildJob turns a finished invocation into an ADR-0010 Job. The caller has
// already checked finishedInvocation.
func buildJob(hostID string, row Unit, u unitProps, s serviceProps, t timerProps) schema.Job {
	started, finished := invocationSpan(row, u, s)
	if started.IsZero() || started.After(finished) {
		// The start instant is unknown (or clock-skewed past the end): keep
		// the one systemd did report rather than invent a duration.
		started = finished
	}
	job := schema.Job{
		ID:             jobID(hostID, row.Name, u.InvocationID),
		JobName:        strings.TrimSuffix(row.Name, ".service"),
		HostID:         hostID,
		StartedAt:      started,
		FinishedAt:     finished,
		DurationSecond: finished.Sub(started).Seconds(),
		Status:         jobStatus(s.Result),
		Trigger:        JobTrigger,
		NextExpected:   usecTime(t.NextElapse),
		Schema:         schema.CurrentSchemaVersion,
	}
	if mainBelongsToInvocation(u, s) {
		switch s.ExecMainCode {
		case cldExited:
			job.ExitCode = schema.KnownExitCode(int(s.ExecMainState))
		case cldKilled, cldDumped:
			// Same convention as bitacora-run: the signal's name and the
			// shell's 128+N exit code.
			job.Signal = syscall.Signal(s.ExecMainState).String()
			job.ExitCode = schema.KnownExitCode(128 + int(s.ExecMainState))
		}
	}
	// Status comes from Result even when it disagrees with the exit code
	// (SuccessExitStatus= can make a non-zero exit a success): systemd's
	// verdict wins, and the code is still reported as it was.
	return job
}

// jobStatus maps systemd's Result to ADR-0010. Result is systemd's own
// verdict on the invocation, already accounting for SuccessExitStatus= and
// friends, so it wins over the raw exit status.
func jobStatus(result string) schema.JobStatus {
	switch result {
	case "success":
		return schema.JobSuccess
	case "timeout":
		return schema.JobTimeout
	case "signal", "core-dump", "oom-kill", "watchdog":
		return schema.JobKilled
	default: // exit-code, resources, start-limit-hit, protocol, exec-condition, …
		return schema.JobFailed
	}
}
