package hubapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/actionconfirm"
	"github.com/bitacora-dev/bitacora/internal/transport"
)

// busyDeviceBackend behaves as a store whose Argon2id slots are all taken.
type busyDeviceBackend struct{ *memoryDeviceTokenBackend }

func (busyDeviceBackend) LookupDeviceToken(context.Context, string) (bool, error) {
	return false, transport.ErrVerifierBusy
}

func busyDeviceStore(t *testing.T) *DeviceTokenStore {
	t.Helper()
	backend := busyDeviceBackend{newMemoryDeviceTokenBackend()}
	if _, err := backend.AddDeviceToken(context.Background(), "", "device-token"); err != nil {
		t.Fatal(err)
	}
	return NewDeviceTokenStore(backend)
}

func assertBusy(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "1" {
		t.Fatalf("status = %d, Retry-After = %q, body = %s; want 503 with Retry-After 1", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
}

func TestSaturatedVerifierIsReportedAs503OnEveryDeviceTokenPath(t *testing.T) {
	devices := busyDeviceStore(t)
	for _, tc := range []struct{ name, method, path string }{
		{"data route guard", http.MethodGet, "/v1/hosts"},
		{"unit visibility read", http.MethodGet, "/v1/unit-visibility?host_id=host-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{Metrics: &fakeMetrics{}, Events: &fakeEvents{}, Devices: devices, Hosts: newFakeTokenAdmin(), Enrollments: newFakeEnrollments()}
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(""))
			req.Header.Set("Authorization", "Bearer device-token")
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			assertBusy(t, rec)
		})
	}
}

func TestSaturatedVerifierIsReportedAs503WhenRedeemingAnEnrollmentCode(t *testing.T) {
	srv, _, enrollments, _ := newEnrollmentServer(t)
	enrollments.redeemErr = transport.ErrVerifierBusy
	assertBusy(t, post(t, srv, "/v1/enroll", "", `{"code":"abc"}`))
}

type busyConfirmer struct{ *actionconfirm.Store }

func (busyConfirmer) Confirm(context.Context, actionconfirm.ConfirmInput) error {
	return transport.ErrVerifierBusy
}

func TestSaturatedVerifierIsReportedAs503WhenConfirmingAnAction(t *testing.T) {
	srv := &Server{Actions: busyConfirmer{actionconfirm.NewStore()}, Humans: fakeHumanIdentity{identity: localOperator}}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/actions/package-operations/confirm", bytes.NewBufferString(`{"host_id":"host-a","operation":"REFRESH_PACKAGE_CACHE","request_id":"abc","action_token":"t"}`)))
	assertBusy(t, rec)
}

func TestDeviceTokenRoutesThrottleAddressesThatKeepSendingBadTokens(t *testing.T) {
	devices := NewDeviceTokenStore()
	if _, err := devices.backend.AddDeviceToken(context.Background(), "", "device-token"); err != nil {
		t.Fatal(err)
	}
	srv := &Server{
		Metrics: &fakeMetrics{}, Events: &fakeEvents{}, Devices: devices,
		ClientAddr:         func(r *http.Request) string { return r.Header.Get("X-Test-Client") },
		DeviceAuthFailures: transport.NewFailedAuthLimiter(2, time.Hour),
	}
	do := func(client, token string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/hosts", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Test-Client", client)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	for range 2 {
		if code := do("9.9.9.9", "bad"); code != http.StatusUnauthorized {
			t.Fatalf("bad token status = %d, want 401", code)
		}
	}
	if code := do("9.9.9.9", "bad"); code != http.StatusTooManyRequests {
		t.Fatalf("past the budget status = %d, want 429", code)
	}
	if code := do("9.9.9.9", "device-token"); code != http.StatusTooManyRequests {
		t.Fatalf("blocked address with a good token status = %d, want 429", code)
	}
	for range 5 {
		// Past authentication this route has nothing configured to serve; only
		// the authentication verdicts matter here.
		if code := do("8.8.8.8", "device-token"); code == http.StatusUnauthorized || code == http.StatusTooManyRequests {
			t.Fatalf("clean address with a good token status = %d", code)
		}
	}
	// With no attributable client (shared proxy address) nothing is throttled.
	for range 5 {
		if code := do("", "bad"); code != http.StatusUnauthorized {
			t.Fatalf("unattributed bad token status = %d, want 401", code)
		}
	}
}

// A backend that completes one comparison and is then cancelled.
type cancelledAfterOneComparison struct{ *memoryDeviceTokenBackend }

func (cancelledAfterOneComparison) LookupDeviceToken(ctx context.Context, token string) (bool, error) {
	hash, err := transport.HashToken("other")
	if err != nil {
		return false, err
	}
	if _, err := transport.VerifyTokenContext(ctx, token, hash); err != nil {
		return false, err
	}
	return false, context.Canceled
}

func TestDeviceTokenBudgetIsRefundedOnlyIfNoComparisonCompleted(t *testing.T) {
	newServer := func(devices *DeviceTokenStore) *Server {
		return &Server{Metrics: &fakeMetrics{}, Events: &fakeEvents{}, Devices: devices,
			ClientAddr:         func(*http.Request) string { return "9.9.9.9" },
			DeviceAuthFailures: transport.NewFailedAuthLimiter(1, time.Hour)}
	}
	request := func(srv *Server) {
		req := httptest.NewRequest(http.MethodGet, "/v1/hosts", nil)
		req.Header.Set("Authorization", "Bearer bad")
		srv.Handler().ServeHTTP(httptest.NewRecorder(), req)
	}

	spent := newServer(NewDeviceTokenStore(cancelledAfterOneComparison{newMemoryDeviceTokenBackend()}))
	request(spent)
	if spent.DeviceAuthFailures.Reserve("9.9.9.9") {
		t.Fatal("a lookup cancelled after a completed comparison was refunded")
	}

	refused := newServer(busyDeviceStore(t))
	request(refused)
	if !refused.DeviceAuthFailures.Reserve("9.9.9.9") {
		t.Fatal("a lookup refused before any comparison was not refunded")
	}
}
