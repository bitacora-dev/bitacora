package packageexecutor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestProcessRejectsUnlistedOperationWithoutRunningCommand(t *testing.T) {
	dir := t.TempDir()
	requestDir := filepath.Join(dir, "requests")
	resultDir := filepath.Join(dir, "results")
	if err := Enqueue(requestDir, Request{ID: "request-1", Operation: RefreshPackageCache, HostID: "host-a"}); err != nil {
		t.Fatal(err)
	}

	called := false
	processed, err := ProcessAll(context.Background(), Config{
		RequestDir: requestDir,
		ResultDir:  resultDir,
		Allowlist:  Allowlist{},
	}, func(context.Context, Operation) ([]byte, int, error) {
		called = true
		return nil, 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if processed != 1 {
		t.Fatalf("processed = %d, want 1", processed)
	}
	if called {
		t.Fatal("unlisted operation ran a command")
	}
	result := readResult(t, resultDir, "request-1")
	if result.Status != StatusFailed || result.ExitCode == 0 || result.Output == "" {
		t.Fatalf("unexpected rejected result: %+v", result)
	}
}

func TestProcessApplyRejectsStaleCacheWithoutRunningCommand(t *testing.T) {
	dir := t.TempDir()
	requestDir := filepath.Join(dir, "requests")
	resultDir := filepath.Join(dir, "results")
	stamp := filepath.Join(dir, "update-success-stamp")
	if err := os.WriteFile(stamp, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * time.Hour)
	if err := os.Chtimes(stamp, old, old); err != nil {
		t.Fatal(err)
	}
	if err := Enqueue(requestDir, Request{ID: "request-2", Operation: ApplyPendingPackageUpdates, HostID: "host-a"}); err != nil {
		t.Fatal(err)
	}

	called := false
	_, err := ProcessAll(context.Background(), Config{
		RequestDir:     requestDir,
		ResultDir:      resultDir,
		Allowlist:      Allowlist{ApplyPendingPackageUpdates: true},
		CacheStampPath: stamp,
		MaxCacheAge:    time.Hour,
		Now:            time.Now,
	}, func(context.Context, Operation) ([]byte, int, error) {
		called = true
		return nil, 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("stale cache ran package update")
	}
	result := readResult(t, resultDir, "request-2")
	if result.Status != StatusFailed || result.ExitCode == 0 || result.Output == "" {
		t.Fatalf("unexpected stale-cache result: %+v", result)
	}
}

func TestProcessRunsOnlyFixedOperationAndRecordsFailureOutput(t *testing.T) {
	dir := t.TempDir()
	requestDir := filepath.Join(dir, "requests")
	resultDir := filepath.Join(dir, "results")
	if err := Enqueue(requestDir, Request{ID: "request-3", Operation: RefreshPackageCache, HostID: "host-a"}); err != nil {
		t.Fatal(err)
	}

	var got Operation
	_, err := ProcessAll(context.Background(), Config{
		RequestDir: requestDir,
		ResultDir:  resultDir,
		Allowlist:  Allowlist{RefreshPackageCache: true},
	}, func(_ context.Context, operation Operation) ([]byte, int, error) {
		got = operation
		return []byte("repository unavailable\n"), 100, errors.New("exit status 100")
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != RefreshPackageCache {
		t.Fatalf("operation = %q", got)
	}
	result := readResult(t, resultDir, "request-3")
	if result.Status != StatusFailed || result.ExitCode != 100 || result.Output != "repository unavailable\n" {
		t.Fatalf("unexpected failed result: %+v", result)
	}
}

func readResult(t *testing.T, dir, id string) Result {
	t.Helper()
	result, err := ReadResult(filepath.Join(dir, id+".json"))
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestEnqueueAcceptsHubRequestIDsAndRejectsPathLikeIDs(t *testing.T) {
	dir := t.TempDir()
	// The hub issues base64url identifiers (actionconfirm uses RawURLEncoding),
	// so "_" and "-" are both part of the alphabet a real order carries.
	for _, id := range []string{"3M0zmbxLO6l_iNNksVcVRxmB", "-UMnE6RXLfXXnxuFD-jZd6dj"} {
		if err := Enqueue(dir, Request{ID: id, Operation: RefreshPackageCache, HostID: "host-a"}); err != nil {
			t.Fatalf("Enqueue(%q) = %v, want nil", id, err)
		}
	}
	for _, id := range []string{"../escape", "a.b", "a/b", ""} {
		if err := Enqueue(dir, Request{ID: id, Operation: RefreshPackageCache, HostID: "host-a"}); err == nil {
			t.Fatalf("Enqueue(%q) = nil, want error", id)
		}
	}
}

func TestProcessRemovesAcknowledgedResultsWithoutRunningCommands(t *testing.T) {
	dir := t.TempDir()
	requestDir := filepath.Join(dir, "requests")
	resultDir := filepath.Join(dir, "results")
	if err := writeResult(resultDir, Result{Request: Request{ID: "done_1", Operation: RefreshPackageCache, HostID: "host-a"}, Status: StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if err := writeResult(resultDir, Result{Request: Request{ID: "pending-1", Operation: RefreshPackageCache, HostID: "host-a"}, Status: StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	if err := Acknowledge(requestDir, "done_1"); err != nil {
		t.Fatal(err)
	}
	// An acknowledgement whose result is already gone (an earlier sweep that
	// was interrupted) is simply cleared.
	if err := Acknowledge(requestDir, "gone-1"); err != nil {
		t.Fatal(err)
	}
	if !Acknowledged(requestDir, "done_1") {
		t.Fatal("Acknowledged = false right after Acknowledge")
	}

	processed, err := ProcessAll(context.Background(), Config{RequestDir: requestDir, ResultDir: resultDir}, func(context.Context, Operation) ([]byte, int, error) {
		t.Fatal("acknowledgement sweep ran a command")
		return nil, 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if processed != 0 {
		t.Fatalf("processed = %d, want 0 operations", processed)
	}
	if _, err := os.Stat(filepath.Join(resultDir, "done_1.json")); !os.IsNotExist(err) {
		t.Fatalf("acknowledged result still present: %v", err)
	}
	if _, err := os.Stat(filepath.Join(resultDir, "pending-1.json")); err != nil {
		t.Fatalf("unacknowledged result was removed: %v", err)
	}
	entries, err := os.ReadDir(requestDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("request dir after sweep = %v, want empty", entries)
	}
}

func TestAcknowledgeRejectsUnsafeIDs(t *testing.T) {
	for _, id := range []string{"../results/x", "a.json", ""} {
		if err := Acknowledge(t.TempDir(), id); err == nil {
			t.Fatalf("Acknowledge(%q) = nil, want error", id)
		}
	}
}

func TestApplyTimeoutIsReportedAsFailedWithObservedPackageState(t *testing.T) {
	dir := t.TempDir()
	requestDir := filepath.Join(dir, "requests")
	resultDir := filepath.Join(dir, "results")
	stamp := freshStamp(t, dir)
	if err := Enqueue(requestDir, Request{ID: "apply-timeout", Operation: ApplyPendingPackageUpdates, HostID: "host-a"}); err != nil {
		t.Fatal(err)
	}

	_, err := ProcessAll(context.Background(), Config{
		RequestDir:       requestDir,
		ResultDir:        resultDir,
		Allowlist:        Allowlist{ApplyPendingPackageUpdates: true},
		CacheStampPath:   stamp,
		OperationTimeout: 20 * time.Millisecond,
		InspectState: func(context.Context) string {
			return "$ dpkg --audit\nThe following packages are only half configured\n"
		},
	}, func(ctx context.Context, _ Operation) ([]byte, int, error) {
		<-ctx.Done()
		return []byte("Setting up slow-package (2.0) ...\n"), -1, errors.New("signal: terminated")
	})
	if err != nil {
		t.Fatal(err)
	}
	result := readResult(t, resultDir, "apply-timeout")
	if result.Status != StatusFailed {
		t.Fatalf("status = %q, want failed", result.Status)
	}
	for _, want := range []string{"Setting up slow-package (2.0) ...", "timed out after 20ms", "no repair was attempted", "half configured"} {
		if !strings.Contains(result.Output, want) {
			t.Fatalf("output %q does not contain %q", result.Output, want)
		}
	}
}

func TestFailedApplyReportsPackageStateButSuccessAndRefreshDoNot(t *testing.T) {
	tests := []struct {
		name        string
		operation   Operation
		exitCode    int
		wantInspect bool
	}{
		{"failed apply", ApplyPendingPackageUpdates, 100, true},
		{"successful apply", ApplyPendingPackageUpdates, 0, false},
		{"failed refresh", RefreshPackageCache, 100, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			requestDir := filepath.Join(dir, "requests")
			resultDir := filepath.Join(dir, "results")
			if err := Enqueue(requestDir, Request{ID: "op-1", Operation: tt.operation, HostID: "host-a"}); err != nil {
				t.Fatal(err)
			}
			inspected := false
			_, err := ProcessAll(context.Background(), Config{
				RequestDir:     requestDir,
				ResultDir:      resultDir,
				Allowlist:      Allowlist{RefreshPackageCache: true, ApplyPendingPackageUpdates: true},
				CacheStampPath: freshStamp(t, dir),
				InspectState: func(context.Context) string {
					inspected = true
					return "STATE\n"
				},
			}, func(context.Context, Operation) ([]byte, int, error) {
				if tt.exitCode != 0 {
					return []byte("E: Sub-process /usr/bin/dpkg returned an error code (1)\n"), tt.exitCode, errors.New("exit status")
				}
				return []byte("ok\n"), 0, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if inspected != tt.wantInspect {
				t.Fatalf("inspected = %v, want %v", inspected, tt.wantInspect)
			}
			result := readResult(t, resultDir, "op-1")
			if tt.wantInspect && (!strings.Contains(result.Output, "returned an error code") || !strings.Contains(result.Output, "STATE")) {
				t.Fatalf("output %q lacks the command output or the package state", result.Output)
			}
		})
	}
}

func TestRequestIsNotStartedWhenHelperBudgetIsExhausted(t *testing.T) {
	dir := t.TempDir()
	requestDir := filepath.Join(dir, "requests")
	resultDir := filepath.Join(dir, "results")
	if err := Enqueue(requestDir, Request{ID: "late-1", Operation: RefreshPackageCache, HostID: "host-a"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	_, err := ProcessAll(context.Background(), Config{
		RequestDir: requestDir,
		ResultDir:  resultDir,
		Allowlist:  Allowlist{RefreshPackageCache: true},
		Now:        func() time.Time { return now },
		Deadline:   now.Add(10 * time.Second),
	}, func(context.Context, Operation) ([]byte, int, error) {
		t.Fatal("operation started without enough time left before the unit timeout")
		return nil, 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	result := readResult(t, resultDir, "late-1")
	if result.Status != StatusFailed || !strings.Contains(result.Output, "not started") {
		t.Fatalf("unexpected result: %+v", result)
	}
}

func TestProcessPicksUpRequestsStagedWhileItRuns(t *testing.T) {
	dir := t.TempDir()
	requestDir := filepath.Join(dir, "requests")
	resultDir := filepath.Join(dir, "results")
	if err := Enqueue(requestDir, Request{ID: "first", Operation: RefreshPackageCache, HostID: "host-a"}); err != nil {
		t.Fatal(err)
	}
	// systemd does not start an already-running oneshot again, so whatever
	// the agent stages during a run has to be handled by that same run.
	staged := false
	processed, err := ProcessAll(context.Background(), Config{
		RequestDir: requestDir,
		ResultDir:  resultDir,
		Allowlist:  Allowlist{RefreshPackageCache: true},
	}, func(context.Context, Operation) ([]byte, int, error) {
		if !staged {
			staged = true
			if err := Enqueue(requestDir, Request{ID: "second", Operation: RefreshPackageCache, HostID: "host-a"}); err != nil {
				t.Fatal(err)
			}
			if err := Acknowledge(requestDir, "first"); err != nil {
				t.Fatal(err)
			}
		}
		return []byte("ok\n"), 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if processed != 2 {
		t.Fatalf("processed = %d, want 2", processed)
	}
	readResult(t, resultDir, "second")
}

func TestResultIsReadableByTheResultDirectoryGroup(t *testing.T) {
	dir := t.TempDir()
	resultDir := filepath.Join(dir, "results")
	if err := os.MkdirAll(resultDir, 0o750); err != nil {
		t.Fatal(err)
	}
	// Use a supplementary group of the test process when there is one, so the
	// directory group differs from the primary group the file would get by
	// default — the situation of root writing into root:bitacora.
	groups, _ := os.Getgroups()
	for _, g := range groups {
		if g != os.Getgid() {
			if err := os.Chown(resultDir, -1, g); err == nil {
				break
			}
		}
	}
	if err := writeResult(resultDir, Result{Request: Request{ID: "group-1", Operation: RefreshPackageCache, HostID: "host-a"}, Status: StatusSuccess}); err != nil {
		t.Fatal(err)
	}
	dirInfo, err := os.Stat(resultDir)
	if err != nil {
		t.Fatal(err)
	}
	fileInfo, err := os.Stat(filepath.Join(resultDir, "group-1.json"))
	if err != nil {
		t.Fatal(err)
	}
	if fileGID(fileInfo) != fileGID(dirInfo) {
		t.Fatalf("result group = %d, want the result directory group %d", fileGID(fileInfo), fileGID(dirInfo))
	}
	if fileInfo.Mode().Perm() != 0o640 {
		t.Fatalf("result mode = %v, want 0640", fileInfo.Mode().Perm())
	}
}

func freshStamp(t *testing.T, dir string) string {
	t.Helper()
	stamp := filepath.Join(dir, "update-success-stamp")
	if err := os.WriteFile(stamp, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return stamp
}
