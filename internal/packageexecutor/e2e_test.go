package packageexecutor_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/actionconfirm"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/collector/packageactions"
	"github.com/bitacora-dev/bitacora/internal/packageexecutor"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

type jobSink struct{ store *storage.SQLiteStore }

type countingJobSink struct {
	jobSink
	jobs []schema.Job
}

func (s *countingJobSink) AppendJob(j schema.Job) error {
	if err := s.jobSink.AppendJob(j); err != nil {
		return err
	}
	s.jobs = append(s.jobs, j)
	return nil
}

func TestInvalidResultReleasesClaimedOrder(t *testing.T) {
	now := time.Now().UTC()
	valid := packageexecutor.Result{Request: packageexecutor.Request{ID: "order-1", HostID: "host-a", Operation: packageexecutor.RefreshPackageCache}, StartedAt: now, FinishedAt: now, Status: packageexecutor.StatusFailed}
	missingHost := valid
	missingHost.HostID = ""
	wrongID := valid
	wrongID.ID = "other"
	unreadable := packageexecutor.Result{Request: packageexecutor.Request{ID: "order-1"}, StartedAt: now, FinishedAt: now, Status: packageexecutor.StatusFailed, ExitCode: 1}
	encode := func(r packageexecutor.Result) []byte {
		b, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, tt := range []struct {
		name string
		data []byte
	}{
		{"truncated", []byte(`{"broken":`)},
		{"missing host", encode(missingHost)},
		{"mismatched ID", encode(wrongID)},
		{"unreadable request", encode(unreadable)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := storage.NewSQLiteStore(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			order := actionconfirm.PendingOrder{RequestID: "order-1", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE, CreatedAt: now, ExpiresAt: now.Add(time.Minute)}
			if err := store.QueuePendingOrder(ctx, order); err != nil {
				t.Fatal(err)
			}
			if ok, err := store.ClaimPendingOrder(ctx, order.HostID, order.RequestID, now); err != nil || !ok {
				t.Fatalf("claim: %v %v", ok, err)
			}
			requests, results := t.TempDir(), t.TempDir()
			req := packageexecutor.Request{ID: order.RequestID, HostID: order.HostID, Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: order.ExpiresAt.UnixMilli()}
			if err := packageexecutor.StageIntent(requests, req); err != nil {
				t.Fatal(err)
			}
			if err := packageexecutor.PromoteIntent(requests, req.ID); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(results, req.ID+".json"), tt.data, 0600); err != nil {
				t.Fatal(err)
			}
			c := packageactions.New()
			c.ResultDir, c.RequestDir = results, requests
			if err := c.Init(ctx, nil, &collector.HostInfo{ID: order.HostID}); err != nil {
				t.Fatal(err)
			}
			sink := &countingJobSink{jobSink: jobSink{store: store}}
			next := order
			next.RequestID = "order-2"
			if err := store.QueuePendingOrder(ctx, next); !errors.Is(err, actionconfirm.ErrOrderInProgress) {
				t.Fatalf("before failure: %v", err)
			}
			for i := 0; i < 3; i++ {
				if err := c.Collect(ctx, sink); err != nil {
					t.Fatal(err)
				}
			}
			if len(sink.jobs) != 1 || sink.jobs[0].Status != schema.JobFailed {
				t.Fatalf("jobs: %+v", sink.jobs)
			}
			if !packageexecutor.Acknowledged(requests, req.ID) {
				t.Fatal("result not acknowledged")
			}
			ran := false
			if _, err := packageexecutor.ProcessAll(ctx, packageexecutor.Config{RequestDir: requests, ResultDir: results, Allowlist: packageexecutor.Allowlist{RefreshPackageCache: true}}, func(context.Context, packageexecutor.Operation) ([]byte, int, error) { ran = true; return nil, 0, nil }); err != nil {
				t.Fatal(err)
			}
			if ran {
				t.Fatal("acknowledging the invalid result reran the operation")
			}
			if _, err := os.Stat(filepath.Join(results, req.ID+".json")); !os.IsNotExist(err) {
				t.Fatalf("result not cleaned: %v", err)
			}
			if err := store.QueuePendingOrder(ctx, next); err != nil {
				t.Fatalf("new order rejected: %v", err)
			}
		})
	}
}

func (*jobSink) Gauge(string, float64, collector.Labels)   {}
func (*jobSink) Counter(string, float64, collector.Labels) {}
func (*jobSink) Event(collector.Event)                     {}
func (*jobSink) Inventory(collector.Inventory)             {}
func (*jobSink) LogLines(string, []collector.LogLine)      {}
func (s *jobSink) AppendJob(j schema.Job) error            { return s.store.InsertJob(context.Background(), j) }

func TestHumanConfirmedRefreshFlowsThroughClaimExecutorAndInventoryRefresh(t *testing.T) {
	ctx := context.Background()
	store, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	actions := actionconfirm.NewStore(store)
	issued, err := actions.Issue(ctx, actionconfirm.IssueInput{Subject: "operator", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE})
	if err != nil {
		t.Fatal(err)
	}
	if err = actions.Confirm(ctx, actionconfirm.ConfirmInput{Subject: "operator", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE, RequestID: issued.RequestID, Token: issued.Token}); err != nil {
		t.Fatal(err)
	}
	order := actions.NextPendingOrder(ctx, "host-a")
	if order == nil {
		t.Fatal("no order")
	}
	tokens := transport.NewMemoryTokenStore()
	if err = tokens.AddToken("host-a", "agent-token"); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer((&transport.Server{Tokens: tokens, Orders: actions}).Handler())
	defer server.Close()
	client := transport.Client{BaseURL: server.URL, Token: "agent-token", HTTPClient: server.Client()}
	dir := t.TempDir()
	requests, results := filepath.Join(dir, "requests"), filepath.Join(dir, "results")
	req := packageexecutor.Request{ID: order.GetRequestId(), HostID: "host-a", Operation: packageexecutor.RefreshPackageCache, ExpiresAtMs: order.GetExpiresAtMs()}
	if err = packageexecutor.StageIntent(requests, req); err != nil {
		t.Fatal(err)
	}
	if err = client.ClaimPackageOrder(ctx, req.ID); err != nil {
		t.Fatal(err)
	}
	if err = packageexecutor.PromoteIntent(requests, req.ID); err != nil {
		t.Fatal(err)
	}
	sink := &jobSink{store: store}
	picked := schema.Job{ID: req.ID, JobName: string(req.Operation), HostID: req.HostID, StartedAt: time.Now().UTC(), Status: schema.JobRunning, Trigger: "package-order-picked", Schema: schema.CurrentSchemaVersion}
	if err = sink.AppendJob(picked); err != nil {
		t.Fatal(err)
	}
	calls := 0
	c := packageactions.New(func(name string) {
		if name == "pkgupdates" {
			calls++
		}
	})
	c.ResultDir = results
	c.RequestDir = requests
	if err = c.Init(ctx, nil, &collector.HostInfo{ID: "host-a"}); err != nil {
		t.Fatal(err)
	}
	_, err = packageexecutor.ProcessAll(ctx, packageexecutor.Config{RequestDir: requests, ResultDir: results, Allowlist: packageexecutor.Allowlist{RefreshPackageCache: true}}, func(context.Context, packageexecutor.Operation) ([]byte, int, error) {
		if err := c.Collect(ctx, sink); err != nil {
			t.Fatal(err)
		}
		return nil, 0, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = c.Collect(ctx, sink); err != nil {
		t.Fatal(err)
	}
	job, ok, err := store.GetJob(ctx, "host-a", req.ID)
	if err != nil || !ok || job.Status != schema.JobSuccess || calls != 1 {
		t.Fatalf("job=%+v calls=%d err=%v", job, calls, err)
	}
	if _, err = os.Stat(filepath.Join(requests, req.ID+".ack")); err != nil {
		t.Fatal(err)
	}
	if _, err = packageexecutor.ProcessAll(ctx, packageexecutor.Config{RequestDir: requests, ResultDir: results}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(results, req.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("result not cleaned: %v", err)
	}
}
