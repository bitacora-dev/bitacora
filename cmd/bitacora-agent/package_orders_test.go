package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/agentactions"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/packageexecutor"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

type orderSink struct {
	jobs []schema.Job
	logs []collector.LogLine
	err  error
}

func (s *orderSink) AppendJob(j schema.Job) error {
	if s.err != nil {
		return s.err
	}
	s.jobs = append(s.jobs, j)
	return nil
}
func (s *orderSink) LogLines(_ string, lines []collector.LogLine) { s.logs = append(s.logs, lines...) }

func TestCheckPackageExecutor(t *testing.T) {
	request := packageexecutor.Request{ID: "abc", HostID: "host", Operation: packageexecutor.RefreshPackageCache}
	for _, tt := range []struct {
		name  string
		cap   agentactions.ExecutorCapability
		ready bool
	}{
		{"available", agentactions.ExecutorCapability{Binary: "available", PathUnit: "available", ServiceUnit: "available"}, true},
		{"missing", agentactions.ExecutorCapability{Binary: "unavailable", PathUnit: "available", ServiceUnit: "available"}, false},
		{"unknown", agentactions.ExecutorCapability{Binary: "available", PathUnit: "unknown", ServiceUnit: "available"}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := &orderSink{}
			ready, err := checkPackageExecutor(s, request, func() agentactions.ExecutorCapability { return tt.cap }, time.Now())
			if err != nil || ready != tt.ready {
				t.Fatalf("ready=%v err=%v", ready, err)
			}
			if !ready && (len(s.jobs) != 1 || s.jobs[0].Status != schema.JobFailed || len(s.logs) != 1) {
				t.Fatalf("failure not recorded: %+v", s)
			}
		})
	}
}
func TestExpireUnstartedPackageOrders(t *testing.T) {
	for _, tt := range []struct {
		name     string
		elapsed  time.Duration
		evidence string
		fail     bool
	}{
		{"grace", time.Minute, "", false}, {"expired", 3 * time.Minute, "", true}, {"running", 3 * time.Minute, ".running", false}, {"result", 3 * time.Minute, ".json", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			results := t.TempDir()
			now := time.Now()
			req := packageexecutor.Request{ID: "abc", HostID: "host", Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: now.UnixMilli()}
			if err := packageexecutor.StageIntent(dir, req); err != nil {
				t.Fatal(err)
			}
			if err := packageexecutor.PromoteIntent(dir, req.ID); err != nil {
				t.Fatal(err)
			}
			if tt.evidence != "" {
				if err := os.WriteFile(filepath.Join(results, req.ID+tt.evidence), []byte("x"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			s := &orderSink{}
			if err := expirePackageOrders(dir, results, "host", now.Add(tt.elapsed), s, fakeExecutorState{state: "active"}, make(map[string]string)); err != nil {
				t.Fatal(err)
			}
			failed := false
			for _, job := range s.jobs {
				if job.Status == schema.JobFailed {
					failed = true
				}
			}
			if failed != tt.fail {
				t.Fatalf("jobs=%+v", s.jobs)
			}
			if tt.fail {
				if s.jobs[0].Status != schema.JobFailed || s.jobs[0].Trigger != "package-action-rejected" || len(s.logs) != 1 {
					t.Fatalf("expected a terminal failure with a reason: %+v", s)
				}
				for _, suffix := range []string{".claimed", ".json"} {
					if _, err := os.Stat(filepath.Join(dir, req.ID+suffix)); !os.IsNotExist(err) {
						t.Fatalf("%s still exists: %v", suffix, err)
					}
				}
			}
		})
	}
}

func TestExpireUnstartedPackageOrdersRetainsRequestIfJobCannotBeRecorded(t *testing.T) {
	dir := t.TempDir()
	results := t.TempDir()
	now := time.Now()
	req := packageexecutor.Request{ID: "abc", HostID: "host", Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: now.UnixMilli()}
	if err := packageexecutor.StageIntent(dir, req); err != nil {
		t.Fatal(err)
	}
	if err := packageexecutor.PromoteIntent(dir, req.ID); err != nil {
		t.Fatal(err)
	}
	want := errors.New("buffer unavailable")
	s := &orderSink{err: want}
	if err := expirePackageOrders(dir, results, "host", now.Add(3*time.Minute), s, fakeExecutorState{state: "active"}, make(map[string]string)); !errors.Is(err, want) {
		t.Fatalf("error=%v, want %v", err, want)
	}
	for _, suffix := range []string{".claimed", ".expired"} {
		if _, err := os.Stat(filepath.Join(dir, req.ID+suffix)); err != nil {
			t.Fatalf("%s must remain for retry: %v", suffix, err)
		}
	}
}

func TestExpireUnstartedPackageOrdersLeavesHelperOwnedRequest(t *testing.T) {
	dir, results := t.TempDir(), t.TempDir()
	now := time.Now()
	req := packageexecutor.Request{ID: "abc", HostID: "host", Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: now.UnixMilli()}
	if err := packageexecutor.StageIntent(dir, req); err != nil {
		t.Fatal(err)
	}
	if err := packageexecutor.PromoteIntent(dir, req.ID); err != nil {
		t.Fatal(err)
	}
	processing := filepath.Join(dir, req.ID+".json.processing")
	if err := os.Rename(filepath.Join(dir, req.ID+".json"), processing); err != nil {
		t.Fatal(err)
	}
	s := &orderSink{}
	if err := expirePackageOrders(dir, results, "host", now.Add(3*time.Minute), s, fakeExecutorState{state: "active"}, make(map[string]string)); err != nil {
		t.Fatal(err)
	}
	for _, job := range s.jobs {
		if job.Status == schema.JobFailed {
			t.Fatalf("helper-owned request marked failed: %+v", s.jobs)
		}
	}
	if _, err := os.Stat(processing); err != nil {
		t.Fatalf("helper-owned request removed: %v", err)
	}
}

func TestClaimedMarkerServiceLifecycle(t *testing.T) {
	busDown := errors.New("dbus: connection refused")
	for _, tt := range []struct {
		name        string
		state       string
		err         error
		age         time.Duration
		wantStatus  schema.JobStatus // "" means nothing is reported
		wantTrigger string
		wantReason  string
	}{
		{"marker, service inactive, no result", "inactive", nil, 3 * time.Minute, schema.JobFailed, "package-action-rejected", "ended without producing a result (systemd Result: exit-code)"},
		{"marker, service failed, no result", "failed", nil, 3 * time.Minute, schema.JobFailed, "package-action-rejected", "systemd Result: exit-code"},
		{"marker, service active", "active", nil, 3 * time.Minute, schema.JobRunning, "package-order-active", ""},
		{"marker, oneshot still activating", "activating", nil, 3 * time.Minute, schema.JobRunning, "package-order-active", ""},
		{"state unknown before the bound", "", busDown, 3 * time.Minute, schema.JobRunning, "package-order-stalled", ""},
		{"state unknown after the bound", "", busDown, packageExecutorRuntimeLimit + packageExecutorShutdownGrace + time.Minute, schema.JobFailed, "package-action-rejected", "could not be confirmed"},
		{"fresh marker within the settle interval", "inactive", nil, packageMarkerSettle / 2, "", "", ""},
	} {
		for _, marker := range []string{"processing", "running"} {
			t.Run(tt.name+"/"+marker, func(t *testing.T) {
				dir, results := t.TempDir(), t.TempDir()
				now := time.Now()
				started := now.Add(-tt.age)
				req := packageexecutor.Request{ID: "abc", HostID: "host", Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: started.UnixMilli()}
				if err := packageexecutor.StageIntent(dir, req); err != nil {
					t.Fatal(err)
				}
				if err := packageexecutor.PromoteIntent(dir, req.ID); err != nil {
					t.Fatal(err)
				}
				p := filepath.Join(dir, req.ID+".json.processing")
				if err := os.Rename(filepath.Join(dir, req.ID+".json"), p); err != nil {
					t.Fatal(err)
				}
				if marker == "running" {
					p = filepath.Join(results, req.ID+".running")
					if err := os.WriteFile(p, []byte("marker"), 0600); err != nil {
						t.Fatal(err)
					}
					if err := os.Chtimes(filepath.Join(dir, req.ID+".json.processing"), started, started); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.Chtimes(p, started, started); err != nil {
					t.Fatal(err)
				}
				sink := &orderSink{}
				if err := expirePackageOrders(dir, results, "host", now, sink, fakeExecutorState{state: tt.state, err: tt.err}, make(map[string]string)); err != nil {
					t.Fatal(err)
				}
				if tt.wantStatus == "" {
					if len(sink.jobs) != 0 {
						t.Fatalf("fresh marker was touched: %+v", sink.jobs)
					}
					return
				}
				if len(sink.jobs) != 1 || sink.jobs[0].Status != tt.wantStatus || sink.jobs[0].Trigger != tt.wantTrigger {
					t.Fatalf("jobs=%+v, want one %s job with trigger %s", sink.jobs, tt.wantStatus, tt.wantTrigger)
				}
				_, claimedErr := os.Stat(filepath.Join(dir, req.ID+".claimed"))
				_, ackErr := os.Stat(filepath.Join(dir, req.ID+packageexecutor.AckSuffix))
				if tt.wantStatus == schema.JobFailed {
					if len(sink.logs) != 1 || !strings.Contains(sink.logs[0].Message, tt.wantReason) {
						t.Fatalf("reason=%+v, want it to contain %q", sink.logs, tt.wantReason)
					}
					// The agent cleans what it owns and asks the helper, through
					// the acknowledgement, to remove the root-owned marker.
					if !os.IsNotExist(claimedErr) || ackErr != nil {
						t.Fatalf("cleanup: claimed=%v ack=%v", claimedErr, ackErr)
					}
					return
				}
				if claimedErr != nil || !os.IsNotExist(ackErr) {
					t.Fatalf("a running order was cleaned: claimed=%v ack=%v", claimedErr, ackErr)
				}
			})
		}
	}
}

func TestClaimedMarkerReportsEachObservedStateOnce(t *testing.T) {
	dir, results := t.TempDir(), t.TempDir()
	now := time.Now()
	started := now.Add(-time.Minute)
	req := packageexecutor.Request{ID: "abc", HostID: "host", Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: started.UnixMilli()}
	if err := packageexecutor.StageIntent(dir, req); err != nil {
		t.Fatal(err)
	}
	if err := packageexecutor.PromoteIntent(dir, req.ID); err != nil {
		t.Fatal(err)
	}
	running := filepath.Join(results, req.ID+".running")
	if err := os.WriteFile(running, []byte("marker"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(running, started, started); err != nil {
		t.Fatal(err)
	}
	sink, reported := &orderSink{}, make(map[string]string)
	for _, state := range []fakeExecutorState{{state: "activating"}, {state: "activating"}, {err: errors.New("bus down")}, {err: errors.New("bus down")}, {state: "activating"}} {
		if err := expirePackageOrders(dir, results, "host", now, sink, state, reported); err != nil {
			t.Fatal(err)
		}
	}
	var triggers []string
	for _, job := range sink.jobs {
		triggers = append(triggers, job.Trigger)
	}
	if got := strings.Join(triggers, ","); got != "package-order-active,package-order-stalled,package-order-active" {
		t.Fatalf("triggers=%s", got)
	}
}

type fakeExecutorState struct {
	state string
	err   error
}

func (f fakeExecutorState) State() (string, string, error) {
	if f.err != nil {
		return "", "", f.err
	}
	return f.state, "exit-code", nil
}

type intentSink struct {
	orderSink
	running []schema.Job
}

func (s *intentSink) Job(j schema.Job) { s.running = append(s.running, j) }

func TestPackageIntentProcessorClaimsOnlyWhenTheExecutorCanRun(t *testing.T) {
	available := agentactions.ExecutorCapability{Binary: "available", PathUnit: "available", ServiceUnit: "available"}
	for _, tt := range []struct {
		name        string
		capability  agentactions.ExecutorCapability
		expiresIn   time.Duration
		wantClaim   bool
		wantFailed  string
		wantQueued  bool
		wantPicked  bool
		keepsIntent bool
	}{
		{name: "executor unavailable before claim", capability: agentactions.ExecutorCapability{Binary: "available", PathUnit: "available", ServiceUnit: "unavailable"}, expiresIn: time.Minute, wantFailed: "unavailable"},
		{name: "executor state unknown before claim", capability: agentactions.ExecutorCapability{Binary: "unknown", PathUnit: "available", ServiceUnit: "available"}, expiresIn: time.Minute, wantFailed: "cannot be verified"},
		{name: "executor available", capability: available, expiresIn: time.Minute, wantClaim: true, wantQueued: true, wantPicked: true},
		{name: "expired after claim points at clock skew", capability: available, expiresIn: -time.Second, wantClaim: true, wantFailed: "clock skew"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			now := time.Now()
			req := packageexecutor.Request{ID: "abc", HostID: "host", Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: now.Add(tt.expiresIn).UnixMilli()}
			if err := packageexecutor.StageIntent(dir, req); err != nil {
				t.Fatal(err)
			}
			claimed := false
			sink := &intentSink{}
			p := packageIntentProcessor{
				requestDir: dir, hostID: "host",
				allowlist: agentactions.Allowlist{RefreshPackageCache: true},
				detect:    func() agentactions.ExecutorCapability { return tt.capability },
				claim:     func(context.Context, string) error { claimed = true; return nil },
				sink:      sink, mu: &sync.Mutex{}, now: func() time.Time { return now }, logf: t.Logf,
			}
			p.processStaged(context.Background())
			if claimed != tt.wantClaim {
				t.Fatalf("claimed=%v, want %v", claimed, tt.wantClaim)
			}
			if tt.wantFailed != "" {
				if len(sink.jobs) != 1 || sink.jobs[0].Status != schema.JobFailed || len(sink.logs) != 1 || !strings.Contains(sink.logs[0].Message, tt.wantFailed) {
					t.Fatalf("jobs=%+v logs=%+v, want one failed job mentioning %q", sink.jobs, sink.logs, tt.wantFailed)
				}
			} else if len(sink.jobs) != 0 {
				t.Fatalf("unexpected terminal job: %+v", sink.jobs)
			}
			_, queuedErr := os.Stat(filepath.Join(dir, req.ID+".json"))
			if (queuedErr == nil) != tt.wantQueued {
				t.Fatalf("queued=%v, want %v", queuedErr == nil, tt.wantQueued)
			}
			if tt.wantPicked != (len(sink.running) == 1 && sink.running[0].Trigger == "package-order-picked") {
				t.Fatalf("running=%+v", sink.running)
			}
			if _, err := os.Stat(filepath.Join(dir, req.ID+".intent")); !os.IsNotExist(err) {
				t.Fatalf("intent left behind: %v", err)
			}
		})
	}
}

func TestPackageIntentProcessorKeepsTheIntentWhenTheHubIsUnreachable(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	req := packageexecutor.Request{ID: "abc", HostID: "host", Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: now.Add(time.Minute).UnixMilli()}
	if err := packageexecutor.StageIntent(dir, req); err != nil {
		t.Fatal(err)
	}
	p := packageIntentProcessor{
		requestDir: dir, hostID: "host",
		allowlist: agentactions.Allowlist{RefreshPackageCache: true},
		detect: func() agentactions.ExecutorCapability {
			return agentactions.ExecutorCapability{Binary: "available", PathUnit: "available", ServiceUnit: "available"}
		},
		claim: func(context.Context, string) error { return errors.New("connection refused") },
		sink:  &intentSink{}, mu: &sync.Mutex{}, now: func() time.Time { return now }, logf: t.Logf,
	}
	p.processStaged(context.Background())
	if _, err := os.Stat(filepath.Join(dir, req.ID+".intent")); err != nil {
		t.Fatalf("intent dropped on a transient claim failure: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, req.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("unclaimed order was queued: %v", err)
	}
}
