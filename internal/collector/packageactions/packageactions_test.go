package packageactions

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/packageexecutor"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

func TestCollectorFailsInvalidClaimedResultsOnce(t *testing.T) {
	now := time.Now().UTC()
	valid := packageexecutor.Result{Request: packageexecutor.Request{ID: "order-1", HostID: "host-a", Operation: packageexecutor.RefreshPackageCache}, StartedAt: now, FinishedAt: now, Status: packageexecutor.StatusFailed}
	missingHost := valid
	missingHost.HostID = ""
	wrongID := valid
	wrongID.ID = "other-order"
	unreadableRequest := packageexecutor.Result{Request: packageexecutor.Request{ID: "order-1"}, StartedAt: now, FinishedAt: now, Status: packageexecutor.StatusFailed, ExitCode: 1}
	encode := func(r packageexecutor.Result) string {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	for _, tt := range []struct{ name, data, reason string }{
		{"truncated JSON", `{"secret":"never expose`, "JSON"},
		{"missing host", encode(missingHost), "host"},
		{"filename mismatch", encode(wrongID), "ID"},
		{"unreadable request result", encode(unreadableRequest), "host"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			results, requests := t.TempDir(), t.TempDir()
			request := packageexecutor.Request{ID: "order-1", HostID: "host-a", Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: now.Add(time.Minute).UnixMilli()}
			b, err := json.Marshal(request)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(requests, "order-1.claimed"), b, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(results, "order-1.json"), []byte(tt.data), 0600); err != nil {
				t.Fatal(err)
			}
			c := New()
			c.ResultDir, c.RequestDir = results, requests
			if err := c.Init(context.Background(), nil, &collector.HostInfo{ID: "host-a"}); err != nil {
				t.Fatal(err)
			}
			sink := &recordingSink{}
			for i := 0; i < 3; i++ {
				if err := c.Collect(context.Background(), sink); err != nil {
					t.Fatal(err)
				}
			}
			if len(sink.jobs) != 1 || sink.jobs[0].ID != request.ID || sink.jobs[0].Status != schema.JobFailed || sink.jobs[0].JobName != string(request.Operation) {
				t.Fatalf("jobs = %+v", sink.jobs)
			}
			if len(sink.logs) != 1 || !strings.Contains(sink.logs[0].Message, tt.reason) || strings.Contains(sink.logs[0].Message, "secret") || len(sink.logs[0].Message) > 256 {
				t.Fatalf("logs = %+v", sink.logs)
			}
			if !packageexecutor.Acknowledged(requests, request.ID) {
				t.Fatal("missing acknowledgement")
			}
			if _, err := os.Stat(filepath.Join(requests, "order-1.claimed")); !os.IsNotExist(err) {
				t.Fatalf("claim not removed: %v", err)
			}
		})
	}
}

type recordingSink struct {
	jobs []schema.Job
	logs []collector.LogLine
}

func (s *recordingSink) Gauge(string, float64, collector.Labels)   {}
func (s *recordingSink) Counter(string, float64, collector.Labels) {}
func (s *recordingSink) Event(collector.Event)                     {}
func (s *recordingSink) Inventory(collector.Inventory)             {}
func (s *recordingSink) LogLines(_ string, lines []collector.LogLine) {
	s.logs = append(s.logs, lines...)
}
func (s *recordingSink) Job(job schema.Job) { s.jobs = append(s.jobs, job) }

func TestCollectorEmitsTerminalJobAndOutput(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC()
	result := packageexecutor.Result{
		Request:   packageexecutor.Request{ID: "request-1", HostID: "untrusted-host", Operation: packageexecutor.RefreshPackageCache},
		StartedAt: now.Add(-time.Second), FinishedAt: now, Status: packageexecutor.StatusFailed, ExitCode: 100, Output: "failed\n",
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "request-1.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	c := New()
	c.ResultDir = dir
	c.RequestDir = t.TempDir()
	if err := c.Init(context.Background(), nil, &collector.HostInfo{ID: "host-a"}); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != 1 || sink.jobs[0].Status != schema.JobFailed || sink.jobs[0].HostID != "host-a" || sink.jobs[0].ExitCode == nil || *sink.jobs[0].ExitCode != 100 {
		t.Fatalf("jobs = %+v", sink.jobs)
	}
	if len(sink.logs) != 1 || sink.logs[0].Message != "failed" {
		t.Fatalf("logs = %+v", sink.logs)
	}
}

func TestCollectorRequestsPackageInventoryOnlyAfterSuccessfulApply(t *testing.T) {
	tests := []struct {
		name      string
		results   []packageexecutor.Result
		wantCalls int
	}{
		{
			name: "successful apply requests inventory collection",
			results: []packageexecutor.Result{{
				Request:   packageexecutor.Request{ID: "apply-success", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates},
				StartedAt: time.Unix(100, 0), FinishedAt: time.Unix(101, 0), Status: packageexecutor.StatusSuccess,
			}},
			wantCalls: 1,
		},
		{
			name: "failed apply does not request inventory collection",
			results: []packageexecutor.Result{{
				Request:   packageexecutor.Request{ID: "apply-failed", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates},
				StartedAt: time.Unix(100, 0), FinishedAt: time.Unix(101, 0), Status: packageexecutor.StatusFailed,
			}},
			wantCalls: 0,
		},
		{
			name: "successful cache refresh requests inventory collection",
			results: []packageexecutor.Result{{
				Request:   packageexecutor.Request{ID: "cache-refresh", HostID: "host-a", Operation: packageexecutor.RefreshPackageCache},
				StartedAt: time.Unix(100, 0), FinishedAt: time.Unix(101, 0), Status: packageexecutor.StatusSuccess,
			}},
			wantCalls: 1,
		},
		{
			name: "two successful applies request one collection",
			results: []packageexecutor.Result{
				{Request: packageexecutor.Request{ID: "apply-one", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates}, StartedAt: time.Unix(100, 0), FinishedAt: time.Unix(101, 0), Status: packageexecutor.StatusSuccess},
				{Request: packageexecutor.Request{ID: "apply-two", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates}, StartedAt: time.Unix(102, 0), FinishedAt: time.Unix(103, 0), Status: packageexecutor.StatusSuccess},
			},
			wantCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, result := range tt.results {
				data, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, result.ID+".json"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			calls := 0
			c := New(func(name string) {
				if name != "pkgupdates" {
					t.Errorf("requested collector %q, want pkgupdates", name)
				}
				calls++
			})
			c.ResultDir = dir
			c.RequestDir = t.TempDir()
			if err := c.Init(context.Background(), nil, &collector.HostInfo{ID: "host-a"}); err != nil {
				t.Fatal(err)
			}
			if err := c.Collect(context.Background(), &recordingSink{}); err != nil {
				t.Fatal(err)
			}
			if calls != tt.wantCalls {
				t.Fatalf("collection requests = %d, want %d", calls, tt.wantCalls)
			}
		})
	}
}

func TestCollectorImportsEachResultOnceWithoutWriteAccessToResults(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the directory permissions this test relies on")
	}
	resultDir := t.TempDir()
	requestDir := t.TempDir()
	now := time.Now().UTC()
	result := packageexecutor.Result{
		Request:   packageexecutor.Request{ID: "apply_1", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates},
		StartedAt: now.Add(-time.Minute), FinishedAt: now, Status: packageexecutor.StatusSuccess, Output: "done\n",
	}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resultDir, "apply_1.json"), data, 0o640); err != nil {
		t.Fatal(err)
	}
	// The agent's view in production: root:bitacora 0750, readable only.
	if err := os.Chmod(resultDir, 0o550); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(resultDir, 0o750) })

	c := New()
	c.ResultDir, c.RequestDir = resultDir, requestDir
	if err := c.Init(context.Background(), nil, &collector.HostInfo{ID: "host-a"}); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	for cycle := 0; cycle < 3; cycle++ {
		if err := c.Collect(context.Background(), sink); err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
	}
	if len(sink.jobs) != 1 || len(sink.logs) != 1 {
		t.Fatalf("after 3 cycles: %d jobs, %d log lines; want the result imported once", len(sink.jobs), len(sink.logs))
	}
	if !packageexecutor.Acknowledged(requestDir, "apply_1") {
		t.Fatal("imported result was not acknowledged for the helper to remove")
	}
	if _, err := os.Stat(filepath.Join(resultDir, "apply_1.json")); err != nil {
		t.Fatalf("the agent must leave the result for the helper: %v", err)
	}
}

func TestCollectorConfiguresRequestDir(t *testing.T) {
	c := New()
	if c.RequestDir != packageexecutor.DefaultRequestDir {
		t.Fatalf("default RequestDir = %q", c.RequestDir)
	}
	if err := c.Init(context.Background(), collector.Config{"request_dir": "/tmp/requests"}, &collector.HostInfo{ID: "h"}); err != nil {
		t.Fatal(err)
	}
	if c.RequestDir != "/tmp/requests" {
		t.Fatalf("RequestDir = %q", c.RequestDir)
	}
}

// blockingSink holds the first LogLines call until released, standing in for
// an agent buffer that fsyncs every line of a large apt output.
type blockingSink struct {
	recordingSink
	entered, release, timedOut chan struct{}
	started                    atomic.Bool
}

func (s *blockingSink) LogLines(source string, lines []collector.LogLine) {
	if s.started.CompareAndSwap(false, true) {
		close(s.entered)
		select {
		case <-s.release:
		case <-time.After(5 * time.Second):
			close(s.timedOut)
		}
	}
	s.recordingSink.LogLines(source, lines)
}

func TestCollectorDoesNotOverlapASlowImport(t *testing.T) {
	resultDir, requestDir := t.TempDir(), t.TempDir()
	now := time.Now().UTC()
	data, err := json.Marshal(packageexecutor.Result{
		Request:   packageexecutor.Request{ID: "big-apply", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates},
		StartedAt: now.Add(-time.Minute), FinishedAt: now, Status: packageexecutor.StatusSuccess, Output: "Unpacking a\nSetting up a\n",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(resultDir, "big-apply.json"), data, 0o640); err != nil {
		t.Fatal(err)
	}
	c := New()
	c.ResultDir, c.RequestDir = resultDir, requestDir
	if err := c.Init(context.Background(), nil, &collector.HostInfo{ID: "host-a"}); err != nil {
		t.Fatal(err)
	}
	sink := &blockingSink{entered: make(chan struct{}), release: make(chan struct{}), timedOut: make(chan struct{})}
	defer func() {
		select {
		case <-sink.release:
		default:
			close(sink.release)
		}
	}()
	first := make(chan error, 1)
	go func() { first <- c.Collect(context.Background(), sink) }()
	select {
	case <-sink.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("first cycle did not enter the slow import")
	}

	// The runtime gave up on the first cycle (its timeout is short) and
	// starts the next one while the first is still importing. The next one
	// must neither import the same, still unacknowledged, result again nor
	// block until the first finishes — three timeouts in a row disable the
	// collector for the life of the agent.
	second := make(chan error, 1)
	go func() { second <- c.Collect(context.Background(), &sink.recordingSink) }()
	select {
	case err := <-second:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an overlapping cycle waited for the slow import")
	}
	close(sink.release)
	select {
	case err := <-first:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("first cycle did not finish after release")
	}
	select {
	case <-sink.timedOut:
		t.Fatal("slow import timed out before release")
	default:
	}
	if len(sink.jobs) != 1 {
		t.Fatalf("jobs = %d, want the result imported exactly once", len(sink.jobs))
	}
	if !packageexecutor.Acknowledged(requestDir, "big-apply") {
		t.Fatal("slow import was not acknowledged")
	}
}

func TestCollectorRequestsPackageInventoryAfterSuccessfulOperation(t *testing.T) {
	tests := []struct {
		name      string
		results   []packageexecutor.Result
		wantCalls int
	}{
		{
			name: "successful apply requests inventory collection",
			results: []packageexecutor.Result{{
				Request:   packageexecutor.Request{ID: "apply-success", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates},
				StartedAt: time.Unix(100, 0), FinishedAt: time.Unix(101, 0), Status: packageexecutor.StatusSuccess,
			}},
			wantCalls: 1,
		},
		{
			name: "failed apply does not request inventory collection",
			results: []packageexecutor.Result{{
				Request:   packageexecutor.Request{ID: "apply-failed", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates},
				StartedAt: time.Unix(100, 0), FinishedAt: time.Unix(101, 0), Status: packageexecutor.StatusFailed,
			}},
			wantCalls: 0,
		},
		{
			name: "successful cache refresh requests inventory collection",
			results: []packageexecutor.Result{{
				Request:   packageexecutor.Request{ID: "cache-refresh", HostID: "host-a", Operation: packageexecutor.RefreshPackageCache},
				StartedAt: time.Unix(100, 0), FinishedAt: time.Unix(101, 0), Status: packageexecutor.StatusSuccess,
			}},
			wantCalls: 1,
		},
		{
			name: "two successful applies request one collection",
			results: []packageexecutor.Result{
				{Request: packageexecutor.Request{ID: "apply-one", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates}, StartedAt: time.Unix(100, 0), FinishedAt: time.Unix(101, 0), Status: packageexecutor.StatusSuccess},
				{Request: packageexecutor.Request{ID: "apply-two", HostID: "host-a", Operation: packageexecutor.ApplyPendingPackageUpdates}, StartedAt: time.Unix(102, 0), FinishedAt: time.Unix(103, 0), Status: packageexecutor.StatusSuccess},
			},
			wantCalls: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for _, result := range tt.results {
				data, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, result.ID+".json"), data, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			calls := 0
			c := New(func(name string) {
				if name != "pkgupdates" {
					t.Errorf("requested collector %q, want pkgupdates", name)
				}
				calls++
			})
			c.ResultDir = dir
			c.RequestDir = filepath.Join(dir, "acks")
			if err := c.Init(context.Background(), nil, &collector.HostInfo{ID: "host-a"}); err != nil {
				t.Fatal(err)
			}
			if err := c.Collect(context.Background(), &recordingSink{}); err != nil {
				t.Fatal(err)
			}
			if calls != tt.wantCalls {
				t.Fatalf("collection requests = %d, want %d", calls, tt.wantCalls)
			}
		})
	}
}

func TestCollectorReadsRunningAndAcknowledgesTerminalWithoutDeletingRootResults(t *testing.T) {
	dir := t.TempDir()
	results, requests := filepath.Join(dir, "results"), filepath.Join(dir, "requests")
	if err := os.MkdirAll(results, 0750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(requests, 0750); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	running := packageexecutor.Result{Request: packageexecutor.Request{ID: "req-1", HostID: "host-a", Operation: packageexecutor.RefreshPackageCache}, StartedAt: now, Status: packageexecutor.StatusRunning}
	data, _ := json.Marshal(running)
	if err := os.WriteFile(filepath.Join(results, "req-1.running"), data, 0640); err != nil {
		t.Fatal(err)
	}
	c := New()
	c.ResultDir = results
	c.RequestDir = requests
	if err := c.Init(context.Background(), nil, &collector.HostInfo{ID: "host-a"}); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != 1 || sink.jobs[0].Status != schema.JobRunning {
		t.Fatalf("jobs: %+v", sink.jobs)
	}
	finished := running
	finished.Status = packageexecutor.StatusSuccess
	finished.FinishedAt = now.Add(time.Second)
	data, _ = json.Marshal(finished)
	if err := os.WriteFile(filepath.Join(results, "req-1.json"), data, 0640); err != nil {
		t.Fatal(err)
	}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != 2 || sink.jobs[1].Status != schema.JobSuccess {
		t.Fatalf("jobs: %+v", sink.jobs)
	}
	if _, err := os.Stat(filepath.Join(requests, "req-1.ack")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(results, "req-1.json")); err != nil {
		t.Fatal("collector must not delete root-owned result", err)
	}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != 2 {
		t.Fatalf("acknowledged result was sent again: %+v", sink.jobs)
	}
}
