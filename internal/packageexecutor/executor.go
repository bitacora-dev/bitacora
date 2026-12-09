// Package packageexecutor implements the fixed, privileged package operations
// authorized by ADR-0022. It deliberately exposes operations, not commands.
package packageexecutor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	DefaultRequestDir     = "/var/lib/bitacora/package-actions/requests"
	DefaultResultDir      = "/var/lib/bitacora/package-actions/results"
	DefaultCacheStampPath = "/var/lib/apt/periodic/update-success-stamp"
	DefaultMaxCacheAge    = 24 * time.Hour

	// AckSuffix marks an acknowledgement the agent stages in the request
	// directory once it has imported a result. The agent has no write access
	// to the result directory; the helper removes acknowledged results.
	AckSuffix = ".ack"

	// MinOperationBudget is the least time an operation must have before the
	// unit's own timeout for the helper to start it at all.
	MinOperationBudget = time.Minute
)

type Operation string

const (
	RefreshPackageCache        Operation = "refresh-package-cache"
	ApplyPendingPackageUpdates Operation = "apply-pending-package-updates"
)

type Status string

const (
	StatusRunning Status = "running"
	StatusSuccess Status = "success"
	StatusFailed  Status = "failed"
)

// Request is written by the unprivileged agent only after it has validated a
// signed, human-confirmed order. Its fields are identifiers, never arguments.
type Request struct {
	ID          string    `json:"id"`
	Operation   Operation `json:"operation"`
	HostID      string    `json:"host_id"`
	ExpiresAtMs int64     `json:"expires_at_ms"`
}

// Result is consumed by the unprivileged agent to report the terminal job.
// Output is data for the job log, never reinterpreted as an instruction.
type Result struct {
	Request
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at"`
	Status     Status    `json:"status"`
	Executed   bool      `json:"executed"`
	ExitCode   int       `json:"exit_code"`
	Output     string    `json:"output"`
}

type Allowlist struct {
	RefreshPackageCache        bool `json:"refresh_package_cache"`
	ApplyPendingPackageUpdates bool `json:"apply_pending_package_updates"`
}

func (a Allowlist) Allows(operation Operation) bool {
	switch operation {
	case RefreshPackageCache:
		return a.RefreshPackageCache
	case ApplyPendingPackageUpdates:
		return a.ApplyPendingPackageUpdates
	default:
		return false
	}
}

type Config struct {
	RequestDir     string
	ResultDir      string
	Allowlist      Allowlist
	CacheStampPath string
	MaxCacheAge    time.Duration
	Now            func() time.Time

	// OperationTimeout bounds one operation. The helper ends the operation
	// itself so it can still report it; zero means no per-operation bound.
	OperationTimeout time.Duration
	// Deadline is when the helper must have finished everything, a margin
	// before the unit's TimeoutStartSec. An operation never gets a budget
	// that reaches past it, and is not started with less than
	// MinOperationBudget left. Zero means no deadline.
	Deadline time.Time
	// InspectState runs the read-only package-system checks reported after a
	// failed or timed-out apply. It must not change package state.
	InspectState StateInspector
}

// StateInspector returns a human-readable report of the package system's
// state. It is diagnostic data only and never triggers a repair.
type StateInspector func(context.Context) string

// Runner is intentionally an operation-level interface. The production
// adapter owns the two fixed argv arrays; callers cannot supply an argv.
type Runner func(context.Context, Operation) (output []byte, exitCode int, err error)

// Enqueue atomically writes a request for the systemd path unit. It rejects
// unsafe IDs so no untrusted value becomes a pathname.
func Enqueue(dir string, request Request) error {
	if !validID(request.ID) || !validOperation(request.Operation) || request.HostID == "" || request.ExpiresAtMs <= 0 {
		return fmt.Errorf("package action: invalid request")
	}
	data, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("package action: marshal request: %w", err)
	}
	return writeAtomic(filepath.Join(dir, request.ID+".json"), data, 0o640, -1)
}

// ProcessAll consumes each staged request once. It never executes an operation
// that is absent from the helper's independently loaded local allowlist.
func ProcessAll(ctx context.Context, cfg Config, run Runner) (int, error) {
	if cfg.RequestDir == "" {
		cfg.RequestDir = DefaultRequestDir
	}
	if cfg.ResultDir == "" {
		cfg.ResultDir = DefaultResultDir
	}
	if cfg.CacheStampPath == "" {
		cfg.CacheStampPath = DefaultCacheStampPath
	}
	if cfg.MaxCacheAge <= 0 {
		cfg.MaxCacheAge = DefaultMaxCacheAge
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	// systemd does not start this oneshot again while it is running, so a
	// request or acknowledgement staged during a run is handled by rescanning
	// until a pass finds nothing left to do.
	processed := 0
	for {
		swept, err := sweepAcknowledged(cfg.RequestDir, cfg.ResultDir)
		if err != nil {
			return processed, err
		}
		ran, err := processPending(ctx, cfg, run)
		processed += ran
		if err != nil {
			return processed, err
		}
		if swept == 0 && ran == 0 {
			return processed, nil
		}
	}
}

func processPending(ctx context.Context, cfg Config, run Runner) (int, error) {
	entries, err := os.ReadDir(cfg.RequestDir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("package action: reading requests: %w", err)
	}
	processed := 0
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") || !validID(strings.TrimSuffix(entry.Name(), ".json")) {
			continue
		}
		path := filepath.Join(cfg.RequestDir, entry.Name())
		processing := path + ".processing"
		if err := os.Rename(path, processing); err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return processed, fmt.Errorf("package action: claiming request: %w", err)
		}
		result := processOne(ctx, processing, cfg, run)
		if err := writeResult(cfg.ResultDir, result); err != nil {
			return processed, err
		}
		if err := os.Remove(processing); err != nil && !os.IsNotExist(err) {
			return processed, fmt.Errorf("package action: removing request: %w", err)
		}
		processed++
	}
	return processed, nil
}

// sweepAcknowledged removes every result the agent has acknowledged, then
// the acknowledgement. The result goes first: if the helper stops between
// the two, the leftover acknowledgement is cleared on the next sweep and the
// agent, which skips acknowledged results, never imports the result twice.
func sweepAcknowledged(requestDir, resultDir string) (int, error) {
	entries, err := os.ReadDir(requestDir)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("package action: reading acknowledgements: %w", err)
	}
	swept := 0
	for _, entry := range entries {
		id := strings.TrimSuffix(entry.Name(), AckSuffix)
		if entry.IsDir() || id == entry.Name() || !validID(id) {
			continue
		}
		if err := os.Remove(filepath.Join(resultDir, id+".running")); err != nil && !os.IsNotExist(err) {
			return swept, err
		}
		if err := os.Remove(filepath.Join(resultDir, id+".json")); err != nil && !os.IsNotExist(err) {
			return swept, fmt.Errorf("package action: removing acknowledged result: %w", err)
		}
		if err := os.Remove(filepath.Join(requestDir, entry.Name())); err != nil && !os.IsNotExist(err) {
			return swept, fmt.Errorf("package action: removing acknowledgement: %w", err)
		}
		swept++
	}
	return swept, nil
}

// Acknowledge records, in the request directory the agent can write, that
// the result for id has been imported. It carries no data: the only effect
// it can have is that the helper deletes that result.
func Acknowledge(requestDir, id string) error {
	if !validID(id) {
		return fmt.Errorf("package action: invalid acknowledgement ID")
	}
	return writeAtomic(filepath.Join(requestDir, id+AckSuffix), nil, 0o640, -1)
}

// Acknowledged reports whether the agent has already acknowledged id.
func Acknowledged(requestDir, id string) bool {
	if !validID(id) {
		return false
	}
	_, err := os.Stat(filepath.Join(requestDir, id+AckSuffix))
	return err == nil
}

func processOne(ctx context.Context, path string, cfg Config, run Runner) Result {
	started := cfg.Now().UTC()
	request, err := readRequest(path)
	if err != nil {
		return Result{Request: Request{ID: strings.TrimSuffix(filepath.Base(path), ".json.processing")}, StartedAt: started, FinishedAt: cfg.Now().UTC(), Status: StatusFailed, ExitCode: 1, Output: err.Error()}
	}
	result := Result{Request: request, StartedAt: started}
	if request.ExpiresAtMs <= cfg.Now().UnixMilli() {
		result.Status, result.ExitCode, result.Output, result.FinishedAt = StatusFailed, 1, "package operation expired before execution", cfg.Now().UTC()
		return result
	}
	if !cfg.Allowlist.Allows(request.Operation) {
		result.Status, result.ExitCode, result.Output = StatusFailed, 1, "package operation is not enabled in the local helper allowlist"
		result.FinishedAt = cfg.Now().UTC()
		return result
	}
	if request.Operation == ApplyPendingPackageUpdates {
		if err := cacheFresh(cfg.CacheStampPath, cfg.MaxCacheAge, cfg.Now()); err != nil {
			result.Status, result.ExitCode, result.Output = StatusFailed, 1, err.Error()
			result.FinishedAt = cfg.Now().UTC()
			return result
		}
	}
	budget, ok := operationBudget(cfg, started)
	if !ok {
		result.Status, result.ExitCode = StatusFailed, 1
		result.Output = "package operation not started: less than " + MinOperationBudget.String() + " was left before the helper's unit timeout"
		result.FinishedAt = cfg.Now().UTC()
		return result
	}
	running := result
	running.Status = StatusRunning
	data, err := json.Marshal(running)
	if err == nil {
		var info os.FileInfo
		err = os.MkdirAll(cfg.ResultDir, 0750)
		if err == nil {
			info, err = os.Stat(cfg.ResultDir)
		}
		if err == nil {
			err = writeAtomic(filepath.Join(cfg.ResultDir, request.ID+".running"), data, 0640, fileGID(info))
		}
	}
	if err != nil {
		result.Status, result.ExitCode, result.Output, result.FinishedAt = StatusFailed, 1, "could not publish operation start: "+err.Error(), cfg.Now().UTC()
		return result
	}
	result.Executed = true
	runCtx, cancel := ctx, context.CancelFunc(func() {})
	if budget > 0 {
		runCtx, cancel = context.WithTimeout(ctx, budget)
	}
	output, exitCode, err := run(runCtx, request.Operation)
	timedOut := runCtx.Err() == context.DeadlineExceeded
	cancel()
	result.Output, result.ExitCode = string(output), exitCode
	if err == nil && exitCode == 0 && !timedOut {
		result.Status, result.FinishedAt = StatusSuccess, cfg.Now().UTC()
		return result
	}
	result.Status = StatusFailed
	if result.ExitCode == 0 {
		result.ExitCode = 1
	}
	if result.Output == "" && err != nil {
		result.Output = err.Error() + "\n"
	}
	if timedOut {
		result.Output = ensureNewline(result.Output) + fmt.Sprintf("bitacora-package-executor: the operation timed out after %s and was terminated\n", budget)
	}
	if request.Operation == ApplyPendingPackageUpdates && cfg.InspectState != nil {
		result.Output = ensureNewline(result.Output) +
			"--- package system state observed after the failure (read-only checks; no repair was attempted, the package system may need a manual repair) ---\n" +
			cfg.InspectState(ctx)
	}
	result.FinishedAt = cfg.Now().UTC()
	return result
}

// operationBudget returns how long the next operation may run: the
// configured per-operation timeout, shortened so it never reaches past the
// helper deadline. ok is false when too little time is left to start.
func operationBudget(cfg Config, now time.Time) (time.Duration, bool) {
	budget := cfg.OperationTimeout
	if cfg.Deadline.IsZero() {
		return budget, true
	}
	left := cfg.Deadline.Sub(now)
	if left < MinOperationBudget {
		return 0, false
	}
	if budget <= 0 || budget > left {
		budget = left
	}
	return budget, true
}

func ensureNewline(s string) string {
	if s == "" || strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

func cacheFresh(path string, maxAge time.Duration, now time.Time) error {
	info, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("package cache freshness is unavailable: %w", err)
	}
	age := now.Sub(info.ModTime())
	if age > maxAge {
		return fmt.Errorf("package cache is stale (%s old; maximum is %s); refresh it before applying updates", age.Round(time.Second), maxAge)
	}
	return nil
}

func readRequest(path string) (Request, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Request{}, fmt.Errorf("package action: reading request: %w", err)
	}
	var request Request
	decoder := json.NewDecoder(strings.NewReader(string(data)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return Request{}, fmt.Errorf("package action: decoding request: %w", err)
	}
	if !validID(request.ID) || !validOperation(request.Operation) || request.HostID == "" || request.ExpiresAtMs <= 0 {
		return Request{}, fmt.Errorf("package action: invalid request")
	}
	return request, nil
}

func writeResult(dir string, result Result) error {
	data, err := json.Marshal(result)
	if err != nil {
		return fmt.Errorf("package action: marshal result: %w", err)
	}
	if !validID(result.ID) {
		return fmt.Errorf("package action: invalid result request ID")
	}
	// The helper runs as root, so a new file would get root's group and stay
	// unreadable to the agent. Give it the result directory's group instead
	// (root:bitacora from provisioning): readable, still not writable.
	gid := -1
	if info, err := os.Stat(dir); err == nil {
		gid = fileGID(info)
	}
	return writeAtomic(filepath.Join(dir, result.ID+".json"), data, 0o640, gid)
}

func ReadResult(path string) (Result, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Result{}, err
	}
	var result Result
	if err := json.Unmarshal(data, &result); err != nil {
		return Result{}, err
	}
	return result, nil
}

// writeAtomic publishes data at path through a rename. gid, when not -1,
// becomes the file's group before the rename makes it visible.
func writeAtomic(path string, data []byte, mode os.FileMode, gid int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if gid >= 0 {
		if err := tmp.Chown(-1, gid); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

func validOperation(operation Operation) bool {
	return operation == RefreshPackageCache || operation == ApplyPendingPackageUpdates
}

func validID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, r := range id {
		// The hub's request IDs are base64url (RFC 4648 §5): letters, digits,
		// "-" and "_". None of them can form a path separator or "..".
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// fileGID returns the owning group of a file, or -1 when the platform does
// not expose it.
func fileGID(info os.FileInfo) int {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(stat.Gid)
	}
	return -1
}

// StageIntent persists a received order without triggering systemd. The agent
// promotes it only after the hub records its claim.
func StageIntent(dir string, request Request) error {
	if !validID(request.ID) || !validOperation(request.Operation) || request.HostID == "" || request.ExpiresAtMs <= 0 {
		return fmt.Errorf("package action: invalid intent")
	}
	if _, err := os.Stat(filepath.Join(dir, request.ID+".claimed")); err == nil {
		return fmt.Errorf("package action: intent already promoted")
	} else if !os.IsNotExist(err) {
		return err
	}
	data, err := json.Marshal(request)
	if err != nil {
		return err
	}
	return writeAtomic(filepath.Join(dir, request.ID+".intent"), data, 0640, -1)
}
func ReadIntent(path string) (Request, error) { return readRequest(path) }
func PromoteIntent(dir, id string) error {
	if !validID(id) {
		return fmt.Errorf("package action: invalid intent ID")
	}
	intent := filepath.Join(dir, id+".intent")
	data, err := os.ReadFile(intent)
	if err != nil {
		return err
	}
	if err := writeAtomic(filepath.Join(dir, id+".claimed"), data, 0640, -1); err != nil {
		return err
	}
	return os.Rename(intent, filepath.Join(dir, id+".json"))
}
