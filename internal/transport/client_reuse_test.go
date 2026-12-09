package transport

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

type countingListener struct {
	net.Listener
	accepted atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

// ADR-0024: the h2c client used to be rebuilt for every Send, so every batch
// opened a new TCP connection whose read goroutine and buffers were never
// released while the hub kept it open — memory and goroutines that grew
// with the number of batches sent.
func TestClientReusesOneConnectionAcrossSends(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "test-token"); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	counting := &countingListener{Listener: ln}
	srv := (&Server{Tokens: tokens, Idempotency: NewMemoryIdempotencyStore(), Receiver: &recordingReceiver{}}).NewH2CServer(ln.Addr().String())
	go func() { _ = srv.Serve(counting) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	client := &Client{BaseURL: "http://" + ln.Addr().String(), Token: "test-token"}
	for i := 0; i < 5; i++ {
		if _, err := client.Send(context.Background(), sampleBatch("host-a")); err != nil {
			t.Fatalf("send %d: %v", i, err)
		}
	}
	if got := counting.accepted.Load(); got != 1 {
		t.Fatalf("hub accepted %d connections for 5 sends, want 1", got)
	}
}
