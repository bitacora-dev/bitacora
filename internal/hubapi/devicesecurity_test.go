package hubapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
)

func doRequest(t *testing.T, srv *Server, method, path, bearer, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// SEC-01: the very first pairing used to be anonymous (empty device store).
func TestPairingRequiresASessionEvenBeforeAnyDeviceIsPaired(t *testing.T) {
	for name, humans := range map[string]HumanIdentityProvider{
		"no human boundary":    nil,
		"boundary, no session": fakeHumanIdentity{},
	} {
		t.Run(name, func(t *testing.T) {
			srv := &Server{Devices: NewDeviceTokenStore(), Humans: humans}
			rec := doRequest(t, srv, http.MethodPost, "/v1/devices/pair", "", "")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("anonymous pair = %d, want 401 (body %q)", rec.Code, rec.Body.String())
			}
		})
	}
}

// A device token is read-only: it must not be able to mint further devices.
func TestPairingRefusesADeviceTokenWithoutASession(t *testing.T) {
	srv := &Server{Devices: NewDeviceTokenStore(), Humans: fakeHumanIdentity{}}
	token := pairDevice(t, srv.Devices)
	rec := doRequest(t, srv, http.MethodPost, "/v1/devices/pair", token, "")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("pair with a device token only = %d, want 401", rec.Code)
	}
}

func TestPairingWorksWithASession(t *testing.T) {
	srv := &Server{Devices: NewDeviceTokenStore(), Humans: fakeHumanIdentity{identity: localOperator}}
	rec := doRequest(t, srv, http.MethodPost, "/v1/devices/pair", "", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("pair with a session = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
}

// Claim is reached through the SPA, which sits behind the login redirect, so
// the claiming browser always holds a session by then.
func TestClaimRequiresASession(t *testing.T) {
	devices := NewDeviceTokenStore()
	code, _, err := devices.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	anonymous := &Server{Devices: devices, Humans: fakeHumanIdentity{}}
	rec := doRequest(t, anonymous, http.MethodPost, "/v1/devices/claim", "", `{"code":"`+code+`"}`)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous claim = %d, want 401 (body %q)", rec.Code, rec.Body.String())
	}

	// The refused attempt must not burn the code.
	signedIn := &Server{Devices: devices, Humans: fakeHumanIdentity{identity: localOperator}}
	rec = doRequest(t, signedIn, http.MethodPost, "/v1/devices/claim", "", `{"code":"`+code+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim with a session = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
}

// Device tokens must not be able to change anything about hosts.
func TestDeviceTokenCannotMutateHosts(t *testing.T) {
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/v1/hosts", `{"name":"x"}`},
		{http.MethodPost, "/v1/hosts/host-a/revoke", ""},
		{http.MethodPost, "/v1/hosts/host-a/rotate", ""},
		{http.MethodPost, "/v1/enrollments", `{"name":"x"}`},
		{http.MethodPut, "/v1/unit-visibility?host_id=host-a&unit=x.timer", `{"visible":true}`},
	} {
		srv, admin, _, deviceToken := newEnrollmentServer(t)
		if _, err := admin.AddLabeledToken(context.Background(), "host-a", "vps", "token-a"); err != nil {
			t.Fatal(err)
		}
		rec := doRequest(t, srv, tc.method, tc.path, deviceToken, tc.body)
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s with a device token = %d, want 401 (body %q)", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
}

// The same routes keep working for a signed-in operator.
func TestSessionCanStillMutateHosts(t *testing.T) {
	srv, admin, _, _ := newEnrollmentServer(t)
	if _, err := admin.AddLabeledToken(context.Background(), "host-a", "vps", "token-a"); err != nil {
		t.Fatal(err)
	}
	srv.Humans = fakeHumanIdentity{identity: localOperator}
	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/v1/hosts", `{"name":"x"}`, http.StatusCreated},
		{"/v1/enrollments", `{"name":"x"}`, http.StatusCreated},
		{"/v1/hosts/host-a/rotate", "", http.StatusCreated},
		{"/v1/hosts/host-a/revoke", "", http.StatusOK},
	} {
		if rec := doRequest(t, srv, http.MethodPost, tc.path, "", tc.body); rec.Code != tc.want {
			t.Errorf("POST %s with a session = %d, want %d (body %q)", tc.path, rec.Code, tc.want, rec.Body.String())
		}
	}
}

// Device tokens still read.
func TestDeviceTokenStillReads(t *testing.T) {
	srv, _, _, deviceToken := newEnrollmentServer(t)
	srv.Humans = fakeHumanIdentity{}
	rec := doRequest(t, srv, http.MethodGet, "/v1/hosts", deviceToken, "")
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/hosts with a device token = %d, want 200", rec.Code)
	}
}

// SEC-02: listing and revoking devices.
func TestDeviceListAndRevokeRequireASession(t *testing.T) {
	srv := &Server{Devices: NewDeviceTokenStore(), Humans: fakeHumanIdentity{}}
	token := pairDevice(t, srv.Devices)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/devices"},
		{http.MethodPost, "/v1/devices/1/revoke"},
	} {
		if rec := doRequest(t, srv, tc.method, tc.path, token, ""); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s %s without a session = %d, want 401", tc.method, tc.path, rec.Code)
		}
	}
}

func TestRevokedDeviceTokenIsRejectedImmediately(t *testing.T) {
	devices := NewDeviceTokenStore()
	srv := &Server{Devices: devices, Humans: fakeHumanIdentity{}, HostRecords: &fakeHostRecords{}}
	token := pairDevice(t, devices)
	read := func() int {
		return doRequest(t, srv, http.MethodGet, "/v1/hosts", token, "").Code
	}
	if got := read(); got != http.StatusOK {
		t.Fatalf("fresh device token read = %d, want 200", got)
	}

	admin := &Server{Devices: devices, Humans: fakeHumanIdentity{identity: localOperator}}
	list := doRequest(t, admin, http.MethodGet, "/v1/devices", "", "")
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"id"`) {
		t.Fatalf("list devices = %d %q, want one device", list.Code, list.Body.String())
	}
	if rec := doRequest(t, admin, http.MethodPost, "/v1/devices/1/revoke", "", ""); rec.Code != http.StatusOK {
		t.Fatalf("revoke = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if got := read(); got != http.StatusUnauthorized {
		t.Fatalf("revoked device token read = %d, want 401", got)
	}
}

func TestClaimStoresAHashOnlyWhenClaimed(t *testing.T) {
	backend := &countingBackend{DeviceTokenBackend: newMemoryDeviceTokenBackend()}
	devices := NewDeviceTokenStore(backend)
	token := pairDevice(t, devices)
	if backend.added != 1 {
		t.Fatalf("persisted %d tokens after one claim, want 1", backend.added)
	}
	if ok, err := devices.Lookup(context.Background(), token); err != nil || !ok {
		t.Fatalf("claimed token does not authenticate: ok=%v err=%v", ok, err)
	}
}

func TestSetupRequiredHubDoesNotAnswerPairing(t *testing.T) {
	srv := &Server{Devices: NewDeviceTokenStore(), Humans: setupBoundary{required: true}}
	for _, path := range []string{"/v1/devices/pair", "/v1/devices/claim", "/v1/devices"} {
		if rec := doRequest(t, srv, http.MethodPost, path, "", `{"code":"x"}`); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s during setup = %d, want 503", path, rec.Code)
		}
	}
}

// An unclaimed pairing must not leave a usable token hash behind.
type countingBackend struct {
	DeviceTokenBackend
	added int
}

func (c *countingBackend) AddDeviceToken(ctx context.Context, label, token string) (int64, error) {
	c.added++
	return c.DeviceTokenBackend.AddDeviceToken(ctx, label, token)
}

func TestAnUnclaimedPairingPersistsNoToken(t *testing.T) {
	backend := &countingBackend{DeviceTokenBackend: newMemoryDeviceTokenBackend()}
	devices := NewDeviceTokenStore(backend)
	if _, _, err := devices.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if backend.added != 0 {
		t.Fatalf("Start persisted %d token hash(es) for a pairing nobody claimed, want 0", backend.added)
	}
}

// pairDevice runs a whole pairing against devices and returns the device
// token the claim handed out, which is what a paired browser holds.
func pairDevice(t testing.TB, devices *DeviceTokenStore) string {
	t.Helper()
	code, _, err := devices.Start(context.Background())
	if err != nil {
		t.Fatalf("starting pairing: %v", err)
	}
	token, ok, err := devices.Claim(context.Background(), code, "test device")
	if err != nil || !ok {
		t.Fatalf("claiming pairing: ok=%v err=%v", ok, err)
	}
	return token
}

// asOperator is passed where a test used to pass a device token to reach a
// mutating route: it makes the request carry a signed-in session instead.
const asOperator = "test-operator-session"

// sessionHeaderHuman is a boundary where a request is signed in only if it
// carries X-Test-Session, so one server can answer both anonymous and
// signed-in callers.
type sessionHeaderHuman struct{}

func (sessionHeaderHuman) HasSession(r *http.Request) bool {
	return r.Header.Get("X-Test-Session") != ""
}

func (sessionHeaderHuman) Identity(r *http.Request) (hubauth.Identity, bool) {
	if r.Header.Get("X-Test-Session") == "" {
		return hubauth.Identity{}, false
	}
	return localOperator, true
}

// authorize sets the credential a test asked for: the operator session
// marker, a bearer device token, or nothing.
func authorize(req *http.Request, credential string) {
	switch credential {
	case "":
	case asOperator:
		req.Header.Set("X-Test-Session", "1")
	default:
		req.Header.Set("Authorization", "Bearer "+credential)
	}
}

// A device token reads every host and ignores ADR-0023 scope, so a person who
// cannot read every host must not be able to claim one, and the refusal must
// not burn the code.
func TestClaimRefusesAPersonWhoCannotReadEveryHostWithoutConsumingTheCode(t *testing.T) {
	devices := NewDeviceTokenStore()
	code, _, err := devices.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	scoped := &Server{Devices: devices, Humans: fakeHumanIdentity{identity: localOperator},
		HostScopes: assignedScopes{localOperator.Subject: {Hosts: map[string]hubauth.HostCapabilities{"host-a": {View: true, Operate: true}}}}}
	rec := doRequest(t, scoped, http.MethodPost, "/v1/devices/claim", "", `{"code":"`+code+`"}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("claim by a scoped person = %d, want 403 (body %q)", rec.Code, rec.Body.String())
	}

	reader := &Server{Devices: devices, Humans: fakeHumanIdentity{identity: localOperator},
		HostScopes: assignedScopes{localOperator.Subject: {AllHosts: hubauth.HostCapabilities{View: true}}}}
	rec = doRequest(t, reader, http.MethodPost, "/v1/devices/claim", "", `{"code":"`+code+`"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim by a person who reads every host = %d, want 200: the refusal must not consume the code (body %q)", rec.Code, rec.Body.String())
	}
}
