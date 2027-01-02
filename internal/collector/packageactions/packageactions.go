// Package packageactions imports terminal results written by the privileged
// ADR-0022 package helper. The agent only reads those files and sends jobs.
//
// The agent cannot write the root-owned result directory, so it cannot remove
// a result it has imported. Instead it stages an acknowledgement in the
// request directory, which it can already write; that wakes the helper, which
// deletes the result. Results with an acknowledgement are never imported
// again, so each one is imported exactly once and none accumulates.
package packageactions

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/packageexecutor"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

type Collector struct {
	ResultDir  string
	RequestDir string
	// importing serializes cycles. Every output line is fsynced into the
	// agent buffer, so importing a large upgrade takes longer than the
	// runtime's collect timeout; the runtime then starts the next cycle while
	// this one still runs.
	importing         sync.Mutex
	reportedRunning   map[string]bool
	hostID            string
	requestCollection func(string)
}

// New creates the collector that imports completed package actions. The
// callback requests collection through the runtime without coupling this
// package to the scheduler implementation.
func New(requestCollection ...func(string)) *Collector {
	c := &Collector{ResultDir: packageexecutor.DefaultResultDir, RequestDir: packageexecutor.DefaultRequestDir, reportedRunning: make(map[string]bool)}
	if len(requestCollection) > 0 {
		c.requestCollection = requestCollection[0]
	}
	return c
}

func (c *Collector) Name() string                     { return "package-actions" }
func (c *Collector) Requires() []collector.Capability { return nil }
func (c *Collector) Close() error                     { return nil }

func (c *Collector) Init(_ context.Context, cfg collector.Config, host *collector.HostInfo) error {
	c.hostID = host.ID
	if value, ok := cfg["result_dir"].(string); ok && value != "" {
		c.ResultDir = value
	}
	if value, ok := cfg["request_dir"].(string); ok && value != "" {
		c.RequestDir = value
	}
	return nil
}

// Collect imports every unacknowledged result. A cycle that starts while an
// earlier one is still importing returns at once: importing the same result
// twice would duplicate it, and waiting would time out again — three
// timeouts in a row disable the collector until the agent restarts. The
// earlier cycle keeps going after the runtime stops waiting for it, so its
// result is still imported and acknowledged.
func (c *Collector) Collect(_ context.Context, sink collector.Sink) error {
	if !c.importing.TryLock() {
		return nil
	}
	defer c.importing.Unlock()
	entries, err := os.ReadDir(c.ResultDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	refreshPackageInventory := false
	// Running evidence is root-owned. Keep it until the helper processes an
	// acknowledgement, and send each start at most once per agent process.
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".running") {
			continue
		}
		result, err := packageexecutor.ReadResult(filepath.Join(c.ResultDir, entry.Name()))
		if err != nil || result.Status != packageexecutor.StatusRunning || result.StartedAt.IsZero() || result.ID == "" || result.HostID == "" || entry.Name() != result.ID+".running" || (result.Operation != packageexecutor.RefreshPackageCache && result.Operation != packageexecutor.ApplyPendingPackageUpdates) || c.reportedRunning[result.ID] {
			continue
		}
		if _, err := os.Stat(filepath.Join(c.RequestDir, result.ID+".ack")); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		job := schema.Job{ID: result.ID, JobName: string(result.Operation), HostID: c.hostID, StartedAt: result.StartedAt, Status: schema.JobRunning, Trigger: "systemd-path", Schema: schema.CurrentSchemaVersion}
		if err := appendJob(sink, job); err != nil {
			return err
		}
		c.reportedRunning[result.ID] = true
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if packageexecutor.Acknowledged(c.RequestDir, strings.TrimSuffix(entry.Name(), ".json")) {
			continue
		}
		path := filepath.Join(c.ResultDir, entry.Name())
		result, err := packageexecutor.ReadResult(path)
		if reason := invalidResultReason(result, entry.Name(), err); reason != "" {
			// The claimed request supplies trusted identity even when the result
			// is unreadable. Results are published by atomic rename, never in place.
			id := strings.TrimSuffix(entry.Name(), ".json")
			request, claimErr := packageexecutor.ReadIntent(filepath.Join(c.RequestDir, id+".claimed"))
			if claimErr != nil || request.ID != id || request.HostID != c.hostID {
				continue
			}
			// A result is terminal evidence: remove any still-pending request
			// before acknowledging it, so cleanup cannot cause another run.
			if err := os.Remove(filepath.Join(c.RequestDir, id+".json")); err != nil && !os.IsNotExist(err) {
				return err
			}
			now := time.Now().UTC()
			job := schema.Job{ID: id, JobName: string(request.Operation), HostID: c.hostID, StartedAt: now, FinishedAt: now, Status: schema.JobFailed, ExitCode: schema.KnownExitCode(1), Trigger: "package-action-rejected", Schema: schema.CurrentSchemaVersion}
			if err := appendJob(sink, job); err != nil {
				return err
			}
			sink.LogLines("package-action", []collector.LogLine{{TS: now, HostID: c.hostID, Source: "package-action", UnitOrContainer: id, Message: "Package result unreadable or invalid: " + reason}})
			if err := packageexecutor.Acknowledge(c.RequestDir, id); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(c.RequestDir, id+".claimed")); err != nil && !os.IsNotExist(err) {
				return err
			}
			delete(c.reportedRunning, id)
			continue
		}
		job := schema.Job{ID: result.ID, JobName: string(result.Operation), HostID: c.hostID,
			StartedAt: result.StartedAt, FinishedAt: result.FinishedAt,
			DurationSecond: result.FinishedAt.Sub(result.StartedAt).Seconds(),
			Status:         terminalStatus(result.Status), ExitCode: schema.KnownExitCode(result.ExitCode),
			Trigger: "systemd-path", Schema: schema.CurrentSchemaVersion}
		if !result.Executed {
			job.Trigger = "package-action-rejected"
		}
		if err := appendJob(sink, job); err != nil {
			return err
		}
		if result.Output != "" {
			sink.LogLines("package-action", outputLines(result, c.hostID))
		}
		if err := os.Remove(filepath.Join(c.RequestDir, result.ID+".claimed")); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := packageexecutor.Acknowledge(c.RequestDir, result.ID); err != nil {
			return err
		}

		delete(c.reportedRunning, result.ID)
		refreshPackageInventory = refreshPackageInventory || shouldRefreshPackageInventory(result)
	}
	if refreshPackageInventory && c.requestCollection != nil {
		c.requestCollection("pkgupdates")
	}
	return nil
}

// Reasons intentionally exclude input bytes and operating system error text.
func invalidResultReason(result packageexecutor.Result, name string, err error) string {
	if err != nil {
		var syntax *json.SyntaxError
		var typeError *json.UnmarshalTypeError
		if errors.As(err, &syntax) {
			return fmt.Sprintf("invalid JSON at byte %d", syntax.Offset)
		}
		if errors.As(err, &typeError) {
			return fmt.Sprintf("invalid JSON value at byte %d", typeError.Offset)
		}
		return "result could not be read"
	}
	if result.ID+".json" != name {
		return "result ID does not match filename"
	}
	if result.HostID == "" {
		return "missing host ID"
	}
	if result.StartedAt.IsZero() || result.FinishedAt.IsZero() {
		return "missing start or finish time"
	}
	if result.Operation != packageexecutor.RefreshPackageCache && result.Operation != packageexecutor.ApplyPendingPackageUpdates {
		return "invalid operation"
	}
	if result.Status != packageexecutor.StatusSuccess && result.Status != packageexecutor.StatusFailed {
		return "invalid terminal status"
	}
	return ""
}

func appendJob(sink collector.Sink, job schema.Job) error {
	if jobs, ok := sink.(interface{ AppendJob(schema.Job) error }); ok {
		return jobs.AppendJob(job)
	}
	if jobs, ok := sink.(interface{ Job(schema.Job) }); ok {
		jobs.Job(job)
	}
	return nil
}

// shouldRefreshPackageInventory follows only the terminal success of the
// human-confirmed package operation. It schedules a read-only collection; it
// never creates, modifies, or derives another action.
func shouldRefreshPackageInventory(result packageexecutor.Result) bool {
	return (result.Operation == packageexecutor.RefreshPackageCache || result.Operation == packageexecutor.ApplyPendingPackageUpdates) && result.Status == packageexecutor.StatusSuccess
}

func validResult(result packageexecutor.Result) bool {
	return result.ID != "" && result.HostID != "" && !result.StartedAt.IsZero() && !result.FinishedAt.IsZero() &&
		(result.Operation == packageexecutor.RefreshPackageCache || result.Operation == packageexecutor.ApplyPendingPackageUpdates) &&
		(result.Status == packageexecutor.StatusSuccess || result.Status == packageexecutor.StatusFailed)
}

func terminalStatus(status packageexecutor.Status) schema.JobStatus {
	if status == packageexecutor.StatusSuccess {
		return schema.JobSuccess
	}
	return schema.JobFailed
}

func outputLines(result packageexecutor.Result, hostID string) []collector.LogLine {
	lines := strings.Split(strings.TrimSuffix(result.Output, "\n"), "\n")
	output := make([]collector.LogLine, 0, len(lines))
	for _, line := range lines {
		if line == "" {
			continue
		}
		output = append(output, collector.LogLine{TS: result.FinishedAt, HostID: hostID, Source: "package-action", UnitOrContainer: result.ID, Message: line})
	}
	return output
}

var _ collector.Collector = (*Collector)(nil)
