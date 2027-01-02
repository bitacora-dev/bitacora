package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type recordingManifestStore struct {
	hostID, hostname, agentVersion string
	receivedAt                     time.Time
}

func (s *recordingManifestStore) RecordHostManifest(_ context.Context, hostID, hostname, agentVersion string, receivedAt time.Time) error {
	s.hostID, s.hostname, s.agentVersion, s.receivedAt = hostID, hostname, agentVersion, receivedAt
	return nil
}

func TestManifest_AuthenticatesTokenAndRecordsMetadata(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "ingest-token"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	store := &recordingManifestStore{}
	srv := &Server{Tokens: tokens, Manifests: store}
	req := httptest.NewRequest(http.MethodPost, "/v1/manifest", strings.NewReader(`{"host_id":"host-a","hostname":"web-01","agent_version":"1.2.3"}`))
	req.Header.Set("Authorization", "Bearer ingest-token")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusNoContent, rec.Body.String())
	}
	if store.hostID != "host-a" || store.hostname != "web-01" || store.agentVersion != "1.2.3" || store.receivedAt.IsZero() {
		t.Fatalf("unexpected recorded manifest: %+v", store)
	}
}

func TestManifest_RejectsHostIDMismatchedWithToken(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "ingest-token"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	srv := &Server{Tokens: tokens, Manifests: &recordingManifestStore{}}
	req := httptest.NewRequest(http.MethodPost, "/v1/manifest", strings.NewReader(`{"host_id":"host-b","hostname":"web-01","agent_version":"1.2.3"}`))
	req.Header.Set("Authorization", "Bearer ingest-token")
	rec := httptest.NewRecorder()

	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
}

type capabilityRecordingStore struct {
	recordingManifestStore
	capsHost string
	caps     []byte
	calls    int
}

func (s *capabilityRecordingStore) RecordHostCapabilities(_ context.Context, hostID string, caps []byte) error {
	s.capsHost, s.caps, s.calls = hostID, caps, s.calls+1
	return nil
}

func postManifest(t *testing.T, store HostManifestRecorder, body string) *httptest.ResponseRecorder {
	t.Helper()
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "ingest-token"); err != nil {
		t.Fatal(err)
	}
	srv := &Server{Tokens: tokens, Manifests: store}
	req := httptest.NewRequest(http.MethodPost, "/v1/manifest", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer ingest-token")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	return rec
}

// ADR-0033 section 5: the hub keeps the manifest's capability object so
// the panel can tell "not declared" (older agent) from "not available:
// <reason>".
func TestManifest_RecordsCapabilityObject(t *testing.T) {
	store := &capabilityRecordingStore{}
	rec := postManifest(t, store, `{"host_id":"host-a","hostname":"web-01","agent_version":"1.2.3",
		"capabilities":{"cpu.consumers":{"available":false,"reason":"cgroup v2 unified hierarchy not mounted"}}}`)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	if store.capsHost != "host-a" || !strings.Contains(string(store.caps), `"cgroup v2 unified hierarchy not mounted"`) {
		t.Fatalf("capabilities not recorded: host=%q caps=%s", store.capsHost, store.caps)
	}
	if store.hostname != "web-01" {
		t.Fatalf("identity not recorded: %+v", store.recordingManifestStore)
	}
}

func TestManifest_IgnoresMissingOrMalformedCapabilities(t *testing.T) {
	for _, body := range []string{
		`{"host_id":"host-a","hostname":"web-01","agent_version":"1.2.3"}`,
		`{"host_id":"host-a","hostname":"web-01","agent_version":"1.2.3","capabilities":null}`,
		`{"host_id":"host-a","hostname":"web-01","agent_version":"1.2.3","capabilities":["cpu.consumers"]}`,
	} {
		store := &capabilityRecordingStore{}
		if rec := postManifest(t, store, body); rec.Code != http.StatusNoContent {
			t.Fatalf("%s: status = %d", body, rec.Code)
		}
		if store.calls != 0 {
			t.Fatalf("%s: recorded %s, want nothing", body, store.caps)
		}
	}
}

func manifestRequestFor(hostID, token string) *http.Request {
	req := httptest.NewRequest(http.MethodPost, ManifestPath, strings.NewReader(`{"host_id":"`+hostID+`","hostname":"web-01","agent_version":"1.2.3"}`))
	req.Header.Set("Authorization", "Bearer "+token)
	return req
}

// The manifest route shares /v1/ingest's per-token limiter: it is a write
// any agent token can make, so it gets the same budget.
func TestManifest_IsRateLimitedPerToken(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "ingest-token"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	store := &recordingManifestStore{}
	srv := &Server{Tokens: tokens, Manifests: store, Limiter: NewPerTokenLimiter(0.001, 1)}

	first := httptest.NewRecorder()
	srv.Handler().ServeHTTP(first, manifestRequestFor("host-a", "ingest-token"))
	if first.Code != http.StatusNoContent {
		t.Fatalf("first manifest status = %d, want %d", first.Code, http.StatusNoContent)
	}
	store.hostID = ""
	second := httptest.NewRecorder()
	srv.Handler().ServeHTTP(second, manifestRequestFor("host-a", "ingest-token"))
	if second.Code != http.StatusTooManyRequests {
		t.Fatalf("second manifest status = %d, want %d", second.Code, http.StatusTooManyRequests)
	}
	if store.hostID != "" {
		t.Fatalf("a throttled manifest was recorded: %+v", store)
	}
}

// Like /v1/ingest, a token bound to a host_id the hub refuses everywhere
// else must not create a host record through the manifest.
func TestManifest_RejectsTokenBoundToInvalidHostID(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("bad host", "ingest-token"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	store := &recordingManifestStore{}
	srv := &Server{Tokens: tokens, Manifests: store}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, manifestRequestFor("bad host", "ingest-token"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusForbidden)
	}
	if store.hostID != "" {
		t.Fatalf("manifest recorded for an invalid host_id: %+v", store)
	}
}

// MaxBodyBytes bounds the manifest exactly as it bounds an ingest batch,
// with the same 413.
func TestManifest_HonoursConfiguredBodyLimit(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "ingest-token"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	store := &recordingManifestStore{}
	srv := &Server{Tokens: tokens, Manifests: store, MaxBodyBytes: 16}
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, manifestRequestFor("host-a", "ingest-token"))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusRequestEntityTooLarge)
	}
	if store.hostID != "" {
		t.Fatalf("an oversized manifest was recorded: %+v", store)
	}
}
