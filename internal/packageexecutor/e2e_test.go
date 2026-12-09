package packageexecutor_test

import (
	"context"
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
