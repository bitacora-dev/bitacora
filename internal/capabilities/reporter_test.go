package capabilities

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// scriptedSender answers each Send with the next error of its script; once
// the script is exhausted every Send succeeds.
type scriptedSender struct {
	mu     sync.Mutex
	script []error
	calls  int
}

func (s *scriptedSender) Send(context.Context, Manifest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	if len(s.script) == 0 {
		return nil
	}
	err := s.script[0]
	s.script = s.script[1:]
	return err
}

// runReporter runs r with a recording wait that lets maxWaits waits pass
// and then cancels, so Run returns. It returns the waits and the log lines.
func runReporter(t *testing.T, r *Reporter, maxWaits int) ([]time.Duration, []string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	var logs []string
	r.Logf = func(format string, args ...any) { logs = append(logs, fmt.Sprintf(format, args...)) }
	r.Jitter = func(d time.Duration) time.Duration { return d }
	r.Wait = func(ctx context.Context, d time.Duration) bool {
		waits = append(waits, d)
		if len(waits) >= maxWaits {
			cancel()
			return false
		}
		return true
	}
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}
	return waits, logs
}

var errUnreachable = errors.New("sending manifest: dial tcp 192.0.2.10:8081: connect: connection refused")

func TestReporter_RetriesWithBackoffUntilTheFirstDelivery(t *testing.T) {
	sender := &scriptedSender{script: []error{errUnreachable, errUnreachable, &StatusError{Code: 503, Status: "503 Service Unavailable"}}}
	r := &Reporter{Sender: sender}
	waits, logs := runReporter(t, r, 4)

	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, time.Hour}
	if !reflect.DeepEqual(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	if sender.calls != 4 {
		t.Fatalf("sends = %d, want 4", sender.calls)
	}
	// One line when delivery starts failing, one when it succeeds: not one
	// per attempt, and a 503 after a network error is the same state.
	if len(logs) != 2 || !strings.Contains(logs[0], "retrying") || !strings.Contains(logs[1], "delivered") {
		t.Fatalf("logs = %q, want one retrying line and one delivered line", logs)
	}
}

func TestReporter_BackoffIsCapped(t *testing.T) {
	script := make([]error, 12)
	for i := range script {
		script[i] = errUnreachable
	}
	r := &Reporter{Sender: &scriptedSender{script: script}}
	waits, logs := runReporter(t, r, 10)
	for _, w := range waits {
		if w > DefaultManifestMaxBackoff {
			t.Fatalf("wait %v over the %v cap: %v", w, DefaultManifestMaxBackoff, waits)
		}
	}
	if waits[len(waits)-1] != DefaultManifestMaxBackoff {
		t.Fatalf("backoff never reached the cap: %v", waits)
	}
	if len(logs) != 1 {
		t.Fatalf("logs = %q, want a single line for a hub that stays down", logs)
	}
}

// An older hub answers 404: the agent keeps working, logs it once and only
// asks again at the slow interval, so an upgraded hub gets the manifest
// without restarting the agent.
func TestReporter_OlderHub404BacksOffToTheSlowIntervalQuietly(t *testing.T) {
	notFound := &StatusError{Code: http.StatusNotFound, Status: "404 Not Found"}
	sender := &scriptedSender{script: []error{notFound, notFound, notFound}}
	r := &Reporter{Sender: sender}
	waits, logs := runReporter(t, r, 4)

	want := []time.Duration{time.Hour, time.Hour, time.Hour, time.Hour}
	if !reflect.DeepEqual(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	if len(logs) != 2 || !strings.Contains(logs[0], "404") || !strings.Contains(logs[1], "delivered") {
		t.Fatalf("logs = %q, want one 404 line and one delivered line", logs)
	}
}

// A refusal that resending the same manifest cannot fix (400, 401, 403)
// is not retried fast either.
func TestReporter_PermanentRefusalUsesTheSlowInterval(t *testing.T) {
	for _, code := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusRequestEntityTooLarge} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			refused := &StatusError{Code: code, Status: fmt.Sprintf("%d %s", code, http.StatusText(code))}
			r := &Reporter{Sender: &scriptedSender{script: []error{refused, refused, refused}}}
			waits, logs := runReporter(t, r, 3)
			if !reflect.DeepEqual(waits, []time.Duration{time.Hour, time.Hour, time.Hour}) {
				t.Fatalf("waits = %v", waits)
			}
			if len(logs) != 1 || !strings.Contains(logs[0], fmt.Sprint(code)) {
				t.Fatalf("logs = %q, want one line naming the status", logs)
			}
		})
	}
}

// 408 and 429 are transient: the fast backoff applies.
func TestReporter_ThrottlingIsTransient(t *testing.T) {
	for _, code := range []int{http.StatusRequestTimeout, http.StatusTooManyRequests} {
		r := &Reporter{Sender: &scriptedSender{script: []error{&StatusError{Code: code, Status: fmt.Sprint(code)}}}}
		waits, _ := runReporter(t, r, 2)
		if !reflect.DeepEqual(waits, []time.Duration{5 * time.Second, time.Hour}) {
			t.Fatalf("%d: waits = %v", code, waits)
		}
	}
}

// After the first delivery the manifest is sent again at the slow interval,
// so a hub whose data was reset gets it back without an agent restart. The
// re-sends are silent while they keep succeeding.
func TestReporter_ResendsPeriodicallyAfterDelivery(t *testing.T) {
	sender := &scriptedSender{}
	r := &Reporter{Sender: sender}
	waits, logs := runReporter(t, r, 3)
	if !reflect.DeepEqual(waits, []time.Duration{time.Hour, time.Hour, time.Hour}) {
		t.Fatalf("waits = %v", waits)
	}
	if sender.calls != 3 {
		t.Fatalf("sends = %d, want 3", sender.calls)
	}
	if len(logs) != 1 {
		t.Fatalf("logs = %q, want only the first delivery", logs)
	}
}

// The slow re-send is spread like the retries, so agents started together
// (a fleet-wide reboot, a rollout) do not hit the hub in the same minute
// every hour.
func TestReporter_SlowIntervalIsJittered(t *testing.T) {
	notFound := &StatusError{Code: http.StatusNotFound, Status: "404 Not Found"}
	refused := &StatusError{Code: http.StatusBadRequest, Status: "400 Bad Request"}
	r := &Reporter{Sender: &scriptedSender{script: []error{nil, notFound, refused}}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var waits []time.Duration
	r.Jitter = func(d time.Duration) time.Duration { return d / 2 }
	r.Wait = func(ctx context.Context, d time.Duration) bool {
		waits = append(waits, d)
		if len(waits) >= 3 {
			cancel()
			return false
		}
		return true
	}
	r.Run(ctx)
	want := []time.Duration{30 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	if !reflect.DeepEqual(waits, want) {
		t.Fatalf("waits = %v, want every slow wait through the jitter: %v", waits, want)
	}
}

// A failure after a delivery starts the fast backoff again from the start.
func TestReporter_FailureAfterDeliveryRestartsTheBackoff(t *testing.T) {
	sender := &scriptedSender{script: []error{nil, errUnreachable, errUnreachable}}
	r := &Reporter{Sender: sender}
	waits, logs := runReporter(t, r, 4)
	want := []time.Duration{time.Hour, 5 * time.Second, 10 * time.Second, time.Hour}
	if !reflect.DeepEqual(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	if len(logs) != 3 {
		t.Fatalf("logs = %q, want delivered, retrying, delivered", logs)
	}
}

// With the real wait, cancelling the context ends Run at once: the agent's
// shutdown never waits for a backoff.
func TestReporter_CancelStopsAPendingWait(t *testing.T) {
	r := &Reporter{Sender: &scriptedSender{script: []error{errUnreachable}}, Logf: func(string, ...any) {}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.Run(ctx); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run kept waiting after its context was cancelled")
	}
}

func TestClient_SendReturnsTheStatusCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer server.Close()

	err := (&Client{BaseURL: server.URL}).Send(context.Background(), Manifest{})
	var statusErr *StatusError
	if !errors.As(err, &statusErr) || statusErr.Code != http.StatusNotFound {
		t.Fatalf("Send error = %#v, want a *StatusError with code 404", err)
	}
	if err.Error() != "hub rejected manifest: status 404 Not Found" {
		t.Fatalf("error text changed: %q", err.Error())
	}
}
