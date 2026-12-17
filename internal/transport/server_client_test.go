package transport

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"

	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

// recordingReceiver is a BatchReceiver test double that records every
// batch it's handed.
type recordingReceiver struct {
	mu      sync.Mutex
	batches []*bitacorapb.Batch
}

type staticOrderSource struct {
	order *bitacorapb.PendingPackageOperation
}

func (s staticOrderSource) NextPendingOrder(_ context.Context, _ string) *bitacorapb.PendingPackageOperation {
	return s.order
}

func (r *recordingReceiver) ReceiveBatch(ctx context.Context, hostID string, batch *bitacorapb.Batch) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.batches = append(r.batches, batch)
	return nil
}

func (r *recordingReceiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.batches)
}

// testServer starts a real Server on loopback, over real TCP, speaking h2c
// — not httptest.NewServer (which doesn't exercise the same HTTP/2
// cleartext path a real agent-to-hub connection uses on Tailscale).
func testServer(t *testing.T, tokens TokenStore, idempotency IdempotencyStore, receiver BatchReceiver) (baseURL string) {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unexpected error listening: %v", err)
	}

	srv := &Server{
		Tokens:      tokens,
		Idempotency: idempotency,
		Receiver:    receiver,
	}
	httpSrv := srv.NewH2CServer(ln.Addr().String())

	go func() {
		_ = httpSrv.Serve(ln)
	}()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})

	return "http://" + ln.Addr().String()
}

func sampleBatch(hostID string) *bitacorapb.Batch {
	return &bitacorapb.Batch{
		BatchId: ulid.Make().String(),
		HostId:  hostID,
		Metrics: []*bitacorapb.Metric{
			{Name: "bitacora_cpu_usage_ratio", HostId: hostID, Value: 0.42, TimestampMs: time.Now().UnixMilli()},
		},
	}
}

func TestEndToEnd_AgentPushesToHubOverLoopback(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	receiver := &recordingReceiver{}
	baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), receiver)

	client := &Client{BaseURL: baseURL, Token: "test-token"}
	batch := sampleBatch("host-a")

	resp, err := client.Send(context.Background(), batch)
	if err != nil {
		t.Fatalf("unexpected error sending batch: %v", err)
	}
	if resp.Duplicate {
		t.Fatal("expected the first send not to be marked duplicate")
	}
	if resp.LastOffset != batch.BatchId {
		t.Fatalf("expected last_offset %q, got %q", batch.BatchId, resp.LastOffset)
	}

	if receiver.count() != 1 {
		t.Fatalf("expected the hub to have received exactly 1 batch, got %d", receiver.count())
	}
}

func TestEndToEnd_IngestResponseCarriesOnlyPendingClosedOperation(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Tokens:      tokens,
		Idempotency: NewMemoryIdempotencyStore(),
		Receiver:    &recordingReceiver{},
		Orders: staticOrderSource{order: &bitacorapb.PendingPackageOperation{
			Operation:   bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE,
			RequestId:   "human-request-1",
			ExpiresAtMs: time.Now().Add(time.Minute).UnixMilli(),
		}},
	}
	httpSrv := srv.NewH2CServer(ln.Addr().String())
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	response, err := (&Client{BaseURL: "http://" + ln.Addr().String(), Token: "test-token"}).Send(context.Background(), sampleBatch("host-a"))
	if err != nil {
		t.Fatalf("sending batch: %v", err)
	}
	if response.GetPendingPackageOperation().GetOperation() != bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE {
		t.Fatalf("unexpected pending operation: %+v", response.GetPendingPackageOperation())
	}
}

func TestEndToEnd_HubWithoutOrdersRemainsCompatible(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatal(err)
	}
	baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), &recordingReceiver{})
	response, err := (&Client{BaseURL: baseURL, Token: "test-token"}).Send(context.Background(), sampleBatch("host-a"))
	if err != nil {
		t.Fatalf("new agent must ingest successfully with an old-style hub: %v", err)
	}
	if response.GetPendingPackageOperation() != nil {
		t.Fatalf("old-style hub unexpectedly sent an order: %+v", response.GetPendingPackageOperation())
	}
}

func TestEndToEnd_DuplicateBatchIsANoOp(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	receiver := &recordingReceiver{}
	baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), receiver)

	client := &Client{BaseURL: baseURL, Token: "test-token"}
	batch := sampleBatch("host-a")

	if _, err := client.Send(context.Background(), batch); err != nil {
		t.Fatalf("unexpected error on first send: %v", err)
	}

	// Retry the exact same batch (same batch_id) — the scenario a real
	// agent hits when a response is lost and it doesn't know whether the
	// first send landed.
	resp, err := client.Send(context.Background(), batch)
	if err != nil {
		t.Fatalf("unexpected error on retry: %v", err)
	}
	if !resp.Duplicate {
		t.Fatal("expected the retried batch to be reported as a duplicate")
	}

	if receiver.count() != 1 {
		t.Fatalf("expected the hub to have received the batch exactly once despite the retry, got %d", receiver.count())
	}
}

func TestEndToEnd_RejectsUnknownToken(t *testing.T) {
	tokens := NewMemoryTokenStore()
	receiver := &recordingReceiver{}
	baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), receiver)

	client := &Client{BaseURL: baseURL, Token: "no-such-token"}
	if _, err := client.Send(context.Background(), sampleBatch("host-a")); err == nil {
		t.Fatal("expected an unknown token to be rejected")
	}
	if receiver.count() != 0 {
		t.Fatal("expected nothing to reach the receiver for a rejected token")
	}
}

func TestEndToEnd_RejectsBatchHostIDMismatchedWithToken(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	receiver := &recordingReceiver{}
	baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), receiver)

	client := &Client{BaseURL: baseURL, Token: "test-token"}
	// The token is bound to host-a, but the batch claims to be from host-b
	// — exactly the "compromised agent forges another host's data" case
	// ADR-0008 says must be rejected.
	if _, err := client.Send(context.Background(), sampleBatch("host-b")); err == nil {
		t.Fatal("expected a batch whose host_id doesn't match the token's bound host to be rejected")
	}
	if receiver.count() != 0 {
		t.Fatal("expected nothing to reach the receiver for a host_id mismatch")
	}
}

func TestEndToEnd_RejectsMissingBatchID(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	receiver := &recordingReceiver{}
	baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), receiver)

	client := &Client{BaseURL: baseURL, Token: "test-token"}
	batch := sampleBatch("host-a")
	batch.BatchId = ""

	if _, err := client.Send(context.Background(), batch); err == nil {
		t.Fatal("expected a batch with no batch_id to be rejected")
	}
}

func TestEndToEnd_RateLimiterRejectsBeyondBurst(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	srv := &Server{
		Tokens:      tokens,
		Idempotency: NewMemoryIdempotencyStore(),
		Receiver:    &recordingReceiver{},
		Limiter:     NewPerTokenLimiter(0.001, 1),
	}
	httpSrv := srv.NewH2CServer(ln.Addr().String())
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})

	client := &Client{BaseURL: "http://" + ln.Addr().String(), Token: "test-token"}

	if _, err := client.Send(context.Background(), sampleBatch("host-a")); err != nil {
		t.Fatalf("expected the first request within burst to succeed, got %v", err)
	}
	if _, err := client.Send(context.Background(), sampleBatch("host-a")); err == nil {
		t.Fatal("expected the second request beyond burst to be rate limited")
	}
}

// A valid token for host-a must not let a batch carry items attributed to
// another host, even when the batch envelope itself names host-a.
func TestEndToEnd_RejectsBatchItemsForAnotherHost(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	now := time.Now().UnixMilli()
	cases := map[string]func(b *bitacorapb.Batch){
		"metric":    func(b *bitacorapb.Batch) { b.Metrics[0].HostId = "host-b" },
		"event":     func(b *bitacorapb.Batch) { b.Events = []*bitacorapb.Event{{Id: "e1", HostId: "host-b"}} },
		"log line":  func(b *bitacorapb.Batch) { b.LogLines = []*bitacorapb.LogLine{{HostId: "host-b", TsMs: now}} },
		"inventory": func(b *bitacorapb.Batch) { b.Inventories = []*bitacorapb.Inventory{{HostId: "host-b"}} },
		"job":       func(b *bitacorapb.Batch) { b.Jobs = []*bitacorapb.Job{{Id: "j1", HostId: "host-b"}} },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			receiver := &recordingReceiver{}
			baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), receiver)
			client := &Client{BaseURL: baseURL, Token: "test-token"}
			batch := sampleBatch("host-a")
			mutate(batch)
			_, err := client.Send(context.Background(), batch)
			if err == nil {
				t.Fatal("expected a batch with an item for another host to be rejected")
			}
			if !strings.Contains(err.Error(), "403") {
				t.Fatalf("expected a 403 rejection, got %v", err)
			}
			if receiver.count() != 0 {
				t.Fatal("expected nothing to reach the receiver")
			}
		})
	}
}

// Items without a host_id are attributed to the authenticated host by the
// receiver, so they stay acceptable.
func TestEndToEnd_AcceptsBatchItemsWithoutHostID(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	receiver := &recordingReceiver{}
	baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), receiver)
	client := &Client{BaseURL: baseURL, Token: "test-token"}
	batch := sampleBatch("host-a")
	batch.Metrics[0].HostId = ""
	if _, err := client.Send(context.Background(), batch); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if receiver.count() != 1 {
		t.Fatalf("expected 1 batch, got %d", receiver.count())
	}
}

func TestEndToEnd_RejectsBatchThatDecompressesPastTheLimit(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	receiver := &recordingReceiver{}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Tokens: tokens, Idempotency: NewMemoryIdempotencyStore(), Receiver: receiver, MaxDecompressedBytes: 64 << 10}
	httpSrv := srv.NewH2CServer(ln.Addr().String())
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})

	body, err := compressZstd(make([]byte, 1<<20))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/v1/ingest", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413, got %d", resp.StatusCode)
	}
	if receiver.count() != 0 {
		t.Fatal("nothing may reach the receiver")
	}
}

// A token bound to an id the hub would refuse everywhere else must not be
// accepted-and-dropped: the batch is rejected loudly and not marked seen.
func TestEndToEnd_RejectsTokenBoundToInvalidHostID(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("../evil", "test-token"); err != nil {
		t.Skipf("store already refuses the id: %v", err)
	}
	receiver := &recordingReceiver{}
	baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), receiver)
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/ingest", bytes.NewReader([]byte("x")))
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", resp.StatusCode)
	}
}

// itemsBelongToHost must cover every repeated item field of Batch, so a new
// item kind cannot be added to the proto without the host check noticing.
func TestItemsBelongToHostCoversEveryRepeatedBatchField(t *testing.T) {
	fields := (&bitacorapb.Batch{}).ProtoReflect().Descriptor().Fields()
	covered := map[string]bool{"metrics": true, "events": true, "log_lines": true, "inventories": true, "jobs": true}
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(i)
		if f.IsList() && !covered[string(f.Name())] {
			t.Errorf("Batch.%s is a repeated field not covered by itemsBelongToHost: update it and this test", f.Name())
		}
	}
	// Each covered field must really be checked.
	for name := range covered {
		b := &bitacorapb.Batch{}
		switch name {
		case "metrics":
			b.Metrics = []*bitacorapb.Metric{{HostId: "other"}}
		case "events":
			b.Events = []*bitacorapb.Event{{HostId: "other"}}
		case "log_lines":
			b.LogLines = []*bitacorapb.LogLine{{HostId: "other"}}
		case "inventories":
			b.Inventories = []*bitacorapb.Inventory{{HostId: "other"}}
		case "jobs":
			b.Jobs = []*bitacorapb.Job{{HostId: "other"}}
		}
		if itemsBelongToHost(b, "me") {
			t.Errorf("%s: foreign host_id accepted", name)
		}
	}
}

func TestEndToEnd_GarbageBodyIsBadRequest(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatal(err)
	}
	baseURL := testServer(t, tokens, NewMemoryIdempotencyStore(), &recordingReceiver{})
	req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/ingest", bytes.NewReader([]byte("not zstd")))
	req.Header.Set("Authorization", "Bearer test-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", resp.StatusCode)
	}
}
