package capabilities

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClient_SendPostsJSONToManifestEndpoint(t *testing.T) {
	var gotPath, gotAuth, gotContentType string
	var gotBody Manifest

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotContentType = r.Header.Get("Content-Type")
		if err := json.NewDecoder(r.Body).Decode(&gotBody); err != nil {
			t.Errorf("decoding request body: %v", err)
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	client := &Client{BaseURL: server.URL, Token: "secret-token"}
	m := Manifest{HostID: "01HOST", Hostname: "myhost", ReportedAt: time.Now(), AgentVersion: "0.1.0"}

	if err := client.Send(context.Background(), m); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if gotPath != ManifestPath {
		t.Errorf("expected path %q, got %q", ManifestPath, gotPath)
	}
	if gotAuth != "Bearer secret-token" {
		t.Errorf("expected bearer token header, got %q", gotAuth)
	}
	if gotContentType != "application/json" {
		t.Errorf("expected JSON content type, got %q", gotContentType)
	}
	if gotBody.HostID != m.HostID {
		t.Errorf("expected host_id %q to round-trip, got %q", m.HostID, gotBody.HostID)
	}
}

func TestClient_SendReturnsErrorOnNon2xx(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	client := &Client{BaseURL: server.URL}
	err := client.Send(context.Background(), Manifest{})
	if err == nil {
		t.Fatal("expected an error for a 401 response")
	}
}

// A redirect is not a delivery: the manifest client never follows one, so a
// 307 to another host neither hands it the manifest body nor turns that
// host's 204 into "delivered".
func TestClient_SendDoesNotFollowRedirects(t *testing.T) {
	var elsewhereHits int
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhereHits++
		w.WriteHeader(http.StatusNoContent)
	}))
	defer elsewhere.Close()
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+ManifestPath, http.StatusTemporaryRedirect)
	}))
	defer hub.Close()

	for name, client := range map[string]*Client{
		"default HTTP client": {BaseURL: hub.URL, Token: "secret-token"},
		"caller HTTP client":  {BaseURL: hub.URL, Token: "secret-token", HTTPClient: &http.Client{}},
	} {
		t.Run(name, func(t *testing.T) {
			err := client.Send(context.Background(), Manifest{HostID: "01HOST"})
			var statusErr *StatusError
			if !errors.As(err, &statusErr) || statusErr.Code != http.StatusTemporaryRedirect {
				t.Fatalf("Send error = %#v, want a *StatusError with code 307", err)
			}
		})
	}
	if elsewhereHits != 0 {
		t.Fatalf("the redirect target received %d manifest requests, want 0", elsewhereHits)
	}
}
