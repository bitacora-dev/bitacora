package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/bitacora-dev/bitacora/internal/agentactions"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/packageexecutor"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/godbus/dbus/v5"
)

// Give systemd two minutes after the order deadline to publish a start or result.
// A request cannot begin execution after its deadline.
const packageStartGrace = 2 * time.Minute

// Match TimeoutStartSec in bitacora-package-executor.service. The extra grace
// lets systemd finish killing its control group before the agent fails a job.
const packageExecutorRuntimeLimit = 30 * time.Minute
const packageExecutorShutdownGrace = 2 * time.Minute
const packageMarkerSettle = 10 * time.Second

type executorStateReader interface {
	State() (string, string, error)
}
type systemdExecutorState struct{}

func (systemdExecutorState) State() (string, string, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return "", "", err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	manager := conn.Object("org.freedesktop.systemd1", "/org/freedesktop/systemd1")
	var path dbus.ObjectPath
	if err = manager.CallWithContext(ctx, "org.freedesktop.systemd1.Manager.GetUnit", 0, "bitacora-package-executor.service").Store(&path); err != nil {
		return "", "", err
	}
	unit := conn.Object("org.freedesktop.systemd1", path)
	var value dbus.Variant
	if err = unit.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.freedesktop.systemd1.Unit", "ActiveState").Store(&value); err != nil {
		return "", "", err
	}
	state, ok := value.Value().(string)
	if !ok {
		return "", "", fmt.Errorf("invalid systemd ActiveState")
	}
	var result dbus.Variant
	if unit.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.freedesktop.systemd1.Service", "Result").Store(&result) == nil {
		if r, ok := result.Value().(string); ok {
			return state, r, nil
		}
	}
	return state, "", nil
}

type packageOrderSink interface {
	AppendJob(schema.Job) error
	LogLines(string, []collector.LogLine)
}

type packageIntentSink interface {
	packageOrderSink
	Job(schema.Job)
}

// packageIntentProcessor turns a staged intent into a claimed request for the
// executor. The hub claim is a network call, so it runs without the staging
// lock: only the file transitions take mu. That keeps a slow hub from delaying
// the ingest response handler, which takes mu to stage new intents. Staging a
// copy of an intent that is still being claimed is harmless (same content),
// and StageIntent refuses once the intent has been promoted to .claimed.
type packageIntentProcessor struct {
	requestDir string
	hostID     string
	allowlist  agentactions.Allowlist
	detect     func() agentactions.ExecutorCapability
	claim      func(context.Context, string) error
	sink       packageIntentSink
	mu         *sync.Mutex
	now        func() time.Time
	logf       func(string, ...any)
}

func (p packageIntentProcessor) removeIntent(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	_ = os.Remove(filepath.Join(p.requestDir, id+".intent"))
}

func (p packageIntentProcessor) process(ctx context.Context, request packageexecutor.Request) {
	// Detect again right before claiming: the capability the dashboard saw
	// travels with the inventory and can be hours old. An executor that is
	// gone now gets a terminal failure and no claim, so the order never
	// becomes "picked" with nothing able to run it.
	ready, err := checkPackageExecutor(p.sink, request, p.detect, p.now())
	if err != nil {
		p.logf("recording unavailable package executor: %v", err)
		return
	}
	if !ready {
		p.removeIntent(request.ID)
		return
	}
	claimCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	err = p.claim(claimCtx, request.ID)
	cancel()
	if err != nil {
		if errors.Is(err, transport.ErrPackageClaimRejected) {
			p.removeIntent(request.ID)
		}
		p.logf("claiming package operation: %v", err)
		return
	}
	allowed := (request.Operation == packageexecutor.RefreshPackageCache && p.allowlist.RefreshPackageCache) || (request.Operation == packageexecutor.ApplyPendingPackageUpdates && p.allowlist.ApplyPendingPackageUpdates)
	if !allowed || request.ExpiresAtMs <= p.now().UnixMilli() {
		reason := "Package operation is not enabled in the agent allowlist."
		if allowed {
			reason = "Package operation expired before execution; check for clock skew between the host and hub."
		}
		if err := failPackageOrder(p.sink, request, p.now(), reason); err != nil {
			p.logf("recording rejected package operation: %v", err)
			return
		}
		p.removeIntent(request.ID)
		return
	}
	p.mu.Lock()
	err = packageexecutor.PromoteIntent(p.requestDir, request.ID)
	p.mu.Unlock()
	if err != nil {
		p.logf("queueing package operation: %v", err)
		return
	}
	p.sink.Job(schema.Job{ID: request.ID, JobName: string(request.Operation), HostID: p.hostID, StartedAt: p.now().UTC(), Status: schema.JobRunning, Trigger: "package-order-picked", Schema: schema.CurrentSchemaVersion})
}

// processStaged handles every intent left in requestDir for this host, for
// instance after a restart between staging and claiming.
func (p packageIntentProcessor) processStaged(ctx context.Context) {
	entries, err := os.ReadDir(p.requestDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".intent") {
			continue
		}
		request, err := packageexecutor.ReadIntent(filepath.Join(p.requestDir, entry.Name()))
		if err != nil || request.HostID != p.hostID || entry.Name() != request.ID+".intent" {
			continue
		}
		p.process(ctx, request)
	}
}

func checkPackageExecutor(sink packageOrderSink, request packageexecutor.Request, detect func() agentactions.ExecutorCapability, now time.Time) (bool, error) {
	capability := detect()
	if capability.Binary == "available" && capability.PathUnit == "available" && capability.ServiceUnit == "available" {
		return true, nil
	}
	return false, failPackageOrder(sink, request, now, "Package executor is unavailable or its state cannot be verified.")
}

func failPackageOrder(sink packageOrderSink, request packageexecutor.Request, now time.Time, reason string) error {
	now = now.UTC()
	if err := sink.AppendJob(schema.Job{ID: request.ID, JobName: string(request.Operation), HostID: request.HostID, StartedAt: now, FinishedAt: now, Status: schema.JobFailed, ExitCode: schema.KnownExitCode(1), Trigger: "package-action-rejected", Schema: schema.CurrentSchemaVersion}); err != nil {
		return err
	}
	sink.LogLines("package-action", []collector.LogLine{{TS: now, HostID: request.HostID, Source: "package-action", UnitOrContainer: request.ID, Message: reason}})
	return nil
}

var executorStateReports = make(map[string]string)

func expireUnstartedPackageOrders(requestDir, resultDir, hostID string, now time.Time, sink packageOrderSink) error {
	return expirePackageOrders(requestDir, resultDir, hostID, now, sink, systemdExecutorState{}, executorStateReports)
}

func expirePackageOrders(requestDir, resultDir, hostID string, now time.Time, sink packageOrderSink, reader executorStateReader, reported map[string]string) error {
	entries, err := os.ReadDir(requestDir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".claimed") {
			continue
		}
		marker := filepath.Join(requestDir, entry.Name())
		request, err := packageexecutor.ReadIntent(marker)
		if err != nil || request.HostID != hostID || entry.Name() != request.ID+".claimed" {
			continue
		}
		resultPath := filepath.Join(resultDir, request.ID+".json")
		if _, err := os.Stat(resultPath); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		var newest time.Time
		for _, marker := range []string{filepath.Join(resultDir, request.ID+".running"), filepath.Join(requestDir, request.ID+".json.processing")} {
			if info, err := os.Stat(marker); err == nil {
				if info.ModTime().After(newest) {
					newest = info.ModTime()
				}
			} else if !os.IsNotExist(err) {
				return err
			}
		}
		if !newest.IsZero() {
			if now.Before(newest.Add(packageMarkerSettle)) {
				continue
			}
			state, result, err := reader.State()
			reason := ""
			if err == nil && (state == "inactive" || state == "failed") {
				reason = "Package executor ended without producing a result"
				if result != "" {
					reason += " (systemd Result: " + result + ")"
				}
			} else if err != nil || (state != "active" && state != "activating" && state != "reloading" && state != "deactivating") {
				// A processing rename preserves the original mtime. The request
				// cannot start after expiry, so use the later of expiry and mtime.
				latest := newest
				if expiry := time.UnixMilli(request.ExpiresAtMs); expiry.After(latest) {
					latest = expiry
				}
				if !now.Before(latest.Add(packageExecutorRuntimeLimit + packageExecutorShutdownGrace)) {
					reason = "Package executor state could not be confirmed after its runtime limit and grace period."
				}
			}
			if reason == "" {
				observed := "package-order-stalled"
				if err == nil && (state == "active" || state == "activating" || state == "reloading") {
					observed = "package-order-active"
				}
				if reported[request.ID] != observed {
					if err := sink.AppendJob(schema.Job{ID: request.ID, JobName: string(request.Operation), HostID: request.HostID, StartedAt: newest.UTC(), Status: schema.JobRunning, Trigger: observed, Schema: schema.CurrentSchemaVersion}); err != nil {
						return err
					}
					reported[request.ID] = observed
				}
				continue
			}
			if _, err := os.Stat(resultPath); err == nil {
				continue
			} else if !os.IsNotExist(err) {
				return err
			}
			delete(reported, request.ID)
			if err := failPackageOrder(sink, request, now, reason); err != nil {
				return err
			}
			// The helper alone removes root-owned results after this acknowledgement.
			if err := packageexecutor.Acknowledge(requestDir, request.ID); err != nil {
				return err
			}
			for _, suffix := range []string{".claimed", ".intent", ".json.processing", ".expired"} {
				if err := os.Remove(filepath.Join(requestDir, request.ID+suffix)); err != nil && !os.IsNotExist(err) {
					return err
				}
			}
			continue
		}
		if now.Before(time.UnixMilli(request.ExpiresAtMs).Add(packageStartGrace)) {
			continue
		}
		// Compete with the helper's atomic rename before declaring failure. If
		// the helper already owns the request, it may still publish a start or
		// result; removing its processing file would race a real operation.
		pending := filepath.Join(requestDir, request.ID+".json")
		if err := os.Rename(pending, filepath.Join(requestDir, request.ID+".expired")); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("reserve expired package request: %w", err)
		}
		if _, err := os.Stat(pending + ".processing"); err == nil {
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		if evidence, err := packageResultEvidence(resultDir, request.ID); err != nil {
			return err
		} else if evidence {
			continue
		}
		// Stat the directory too: an unreadable or missing results directory does not
		// prove that no start/result exists. Missing is safe only when it does not exist.
		if _, err := os.Stat(resultDir); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := failPackageOrder(sink, request, now, "Package executor did not start before the deadline and grace period; check the executor and host clock."); err != nil {
			return err
		}
		for _, suffix := range []string{".expired", ".intent", ".claimed"} {
			if err := os.Remove(filepath.Join(requestDir, request.ID+suffix)); err != nil && !os.IsNotExist(err) {
				return fmt.Errorf("remove expired package request: %w", err)
			}
		}
	}
	return nil
}

func packageResultEvidence(resultDir, id string) (bool, error) {
	for _, suffix := range []string{".running", ".json"} {
		if _, err := os.Stat(filepath.Join(resultDir, id+suffix)); err == nil {
			return true, nil
		} else if !os.IsNotExist(err) {
			return false, err
		}
	}
	return false, nil
}
