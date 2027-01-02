package storage

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/actionconfirm"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
	_ "modernc.org/sqlite"
)

func TestSQLiteActionBackendPersistsHashedSingleUseTokensAndAppendOnlyAudit(t *testing.T) {
	dir := t.TempDir()
	first, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	service := actionconfirm.NewStore(first)
	issued, err := service.Issue(context.Background(), actionconfirm.IssueInput{
		Subject: "human-a", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	service = actionconfirm.NewStore(reopened)
	if err := service.Confirm(context.Background(), actionconfirm.ConfirmInput{
		Subject: "human-a", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE,
		RequestID: issued.RequestID, Token: issued.Token,
	}); err != nil {
		t.Fatalf("confirming persisted token: %v", err)
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}

	afterConsumeRestart, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = afterConsumeRestart.Close() })
	service = actionconfirm.NewStore(afterConsumeRestart)
	if err := service.Confirm(context.Background(), actionconfirm.ConfirmInput{
		Subject: "human-a", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE,
		RequestID: issued.RequestID, Token: issued.Token,
	}); !errors.Is(err, actionconfirm.ErrTokenUsed) {
		t.Fatalf("reused token after restart error = %v, want ErrTokenUsed", err)
	}

	db, err := sql.Open("sqlite", filepath.Join(dir, "hosts.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var hash string
	if err := db.QueryRow(`SELECT token_hash FROM action_tokens WHERE request_id = ?`, issued.RequestID).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	if hash == issued.Token {
		t.Fatal("action token was stored as plaintext")
	}
	if _, err := db.Exec(`UPDATE action_audit_events SET result = 'tampered'`); err == nil {
		t.Fatal("append-only action audit accepted an update")
	}
	if _, err := db.Exec(`DELETE FROM action_audit_events`); err == nil {
		t.Fatal("append-only action audit accepted a delete")
	}
}

func TestSQLiteActionBackendDoesNotReturnExpiredOrders(t *testing.T) {
	store, err := NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	service := actionconfirm.NewStore(store)
	issued, err := service.Issue(context.Background(), actionconfirm.IssueInput{Subject: "human-a", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.Confirm(context.Background(), actionconfirm.ConfirmInput{Subject: "human-a", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE, RequestID: issued.RequestID, Token: issued.Token}); err != nil {
		t.Fatal(err)
	}
	expiredAt := time.Now().UTC().Add(actionconfirm.DefaultTokenTTL + time.Second)
	if order := store.NextPendingOrder(context.Background(), "host-a", expiredAt); order != nil {
		t.Fatalf("expired order was delivered: %+v", order)
	}
}

func TestSQLiteOrderClaimExpiresAndIsHostBound(t *testing.T) {
	store, err := NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now().UTC()
	order := actionconfirm.PendingOrder{RequestID: "claim-1", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE, CreatedAt: now, ExpiresAt: now.Add(time.Minute)}
	if err := store.QueuePendingOrder(context.Background(), order); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.ClaimPendingOrder(context.Background(), "host-b", order.RequestID, now); err != nil || ok {
		t.Fatalf("cross-host claim: %v %v", ok, err)
	}
	if ok, err := store.ClaimPendingOrder(context.Background(), "host-a", order.RequestID, now.Add(2*time.Minute)); err != nil || ok {
		t.Fatalf("expired claim: %v %v", ok, err)
	}
	if status, err := store.PackageOrderStatus(context.Background(), "host-a", order.RequestID, now.Add(2*time.Minute)); err != nil || status.State != "expired" {
		t.Fatalf("unclaimed expired status: %+v %v", status, err)
	}
	if ok, err := store.ClaimPendingOrder(context.Background(), "host-a", order.RequestID, now); err != nil || !ok {
		t.Fatalf("valid claim: %v %v", ok, err)
	}
	status, err := store.PackageOrderStatus(context.Background(), "host-a", order.RequestID, now.Add(2*time.Minute))
	if err != nil || status.State != "picked" {
		t.Fatalf("claimed status: %+v %v", status, err)
	}
	if got := store.NextPendingOrder(context.Background(), "host-a", now); got != nil {
		t.Fatalf("claimed order redelivered: %+v", got)
	}
}

func TestPostgresOrderClaimExpiresAndIsHostBound(t *testing.T) {
	store, err := NewPostgresStore(postgresDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	defer func() {
		if _, err := store.db.Exec(`TRUNCATE package_operation_claims,pending_package_operations,action_tokens,action_audit_events`); err != nil {
			t.Error(err)
		}
	}()
	now := time.Now().UTC()
	ctx := context.Background()
	order := actionconfirm.PendingOrder{RequestID: "pg-claim-1", HostID: "host-a", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE, CreatedAt: now, ExpiresAt: now.Add(time.Minute)}
	if err := store.QueuePendingOrder(ctx, order); err != nil {
		t.Fatal(err)
	}
	if ok, err := store.ClaimPendingOrder(ctx, "host-b", order.RequestID, now); err != nil || ok {
		t.Fatalf("cross-host: %v %v", ok, err)
	}
	if ok, err := store.ClaimPendingOrder(ctx, "host-a", order.RequestID, now.Add(2*time.Minute)); err != nil || ok {
		t.Fatalf("expired: %v %v", ok, err)
	}
	if ok, err := store.ClaimPendingOrder(ctx, "host-a", order.RequestID, now); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if ok, err := store.ClaimPendingOrder(ctx, "host-a", order.RequestID, now.Add(2*time.Minute)); err != nil || !ok {
		t.Fatalf("replay: %v %v", ok, err)
	}
	status, err := store.PackageOrderStatus(ctx, "host-a", order.RequestID, now.Add(2*time.Minute))
	if err != nil || status.State != "picked" {
		t.Fatalf("status: %+v %v", status, err)
	}
	if got := store.NextPendingOrder(ctx, "host-a", now); got != nil {
		t.Fatalf("redelivery: %+v", got)
	}
}

func TestSQLiteBlocksDuplicatePackageOrderUntilTerminal(t *testing.T) {
	s, err := NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	testPackageOrderExclusion(t, s)
}
func TestPostgresBlocksDuplicatePackageOrderUntilTerminal(t *testing.T) {
	s, err := NewPostgresStore(postgresDSN(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	defer s.db.Exec(`DELETE FROM package_operation_claims WHERE host_id='exclusion-test'; DELETE FROM pending_package_operations WHERE host_id='exclusion-test'; DELETE FROM jobs WHERE host_id='exclusion-test'`)
	testPackageOrderExclusion(t, s)
}

type exclusionBackend interface {
	QueuePendingOrder(context.Context, actionconfirm.PendingOrder) error
	ClaimPendingOrder(context.Context, string, string, time.Time) (bool, error)
	InsertJob(context.Context, schema.Job) error
	PackageOrderStatus(context.Context, string, string, time.Time) (actionconfirm.OrderStatus, error)
}

func testPackageOrderExclusion(t *testing.T, s exclusionBackend) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	o := actionconfirm.PendingOrder{RequestID: "exclude-1", HostID: "exclusion-test", Operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE, CreatedAt: now, ExpiresAt: now.Add(time.Minute)}
	if err := s.QueuePendingOrder(ctx, o); err != nil {
		t.Fatal(err)
	}
	duplicate := o
	duplicate.RequestID = "exclude-2"
	if err := s.QueuePendingOrder(ctx, duplicate); !errors.Is(err, actionconfirm.ErrOrderInProgress) {
		t.Fatalf("duplicate pending order: %v, want ErrOrderInProgress", err)
	}
	if ok, err := s.ClaimPendingOrder(ctx, o.HostID, o.RequestID, now); err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	duplicate.CreatedAt = now.Add(2 * time.Minute)
	duplicate.ExpiresAt = now.Add(3 * time.Minute)
	if err := s.QueuePendingOrder(ctx, duplicate); !errors.Is(err, actionconfirm.ErrOrderInProgress) {
		t.Fatalf("duplicate claimed order after expiry: %v, want ErrOrderInProgress", err)
	}
	job := schema.Job{ID: o.RequestID, JobName: "refresh-package-cache", HostID: o.HostID, StartedAt: now, FinishedAt: now.Add(time.Second), Status: schema.JobFailed, ExitCode: schema.KnownExitCode(1), Trigger: "package-action-rejected", Schema: schema.CurrentSchemaVersion}
	if err := s.InsertJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := s.QueuePendingOrder(ctx, duplicate); err != nil {
		t.Fatalf("terminal order blocked new request: %v", err)
	}
	if _, err := s.PackageOrderStatus(ctx, o.HostID, "missing-order", now); !errors.Is(err, actionconfirm.ErrOrderNotFound) {
		t.Fatalf("missing order status: %v, want ErrOrderNotFound", err)
	}
}
