package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/agentkit"
	"github.com/bitacora-dev/bitacora/internal/hubauth"
	"github.com/bitacora-dev/bitacora/internal/websecurity"
)

// unknownAPIPaths are paths under /v1/ that no route serves. They include the
// shape of the reported defect (a mangled installer URL under /v1/agent/) and
// paths next to registered routes, which must not inherit anything from them.
var unknownAPIPaths = []string{
	"/v1/",
	"/v1/agent/",
	"/v1/agent/install",
	"/v1/agent/install.sh%20",
	"/v1/agent/install.sh/extra",
	"/v1/agent/SHA256SUMS",
	"/v1/does-not-exist",
	"/v1/summary/extra",
	"/v1/hosts/some-host/unknown",
	"/v1/devices/some-device/unknown",
}

// assertAPINotFound checks the contract an API client relies on: a 404, a JSON
// body in the {"error": ...} format the API already uses, the security headers
// of every other response, and nothing that could pass for the panel page.
func assertAPINotFound(t *testing.T, method, path string, rec *httptest.ResponseRecorder, wantSecurityHeaders bool) {
	t.Helper()
	if rec.Code != http.StatusNotFound {
		t.Errorf("%s %s = %d (Location %q), want 404", method, path, rec.Code, rec.Header().Get("Location"))
		return
	}
	if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "application/json") {
		t.Errorf("%s %s Content-Type = %q, want application/json", method, path, got)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("%s %s sets Location %q on a 404", method, path, loc)
	}
	if wantSecurityHeaders && (rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Content-Security-Policy") == "") {
		t.Errorf("%s %s 404 lost the security headers: %v", method, path, rec.Header())
	}
	if method == http.MethodHead {
		return
	}
	body := rec.Body.String()
	if strings.Contains(strings.ToLower(body), "<html") || strings.Contains(strings.ToLower(body), "<!doctype") {
		t.Errorf("%s %s answered the panel page: %q", method, path, body)
	}
	var payload map[string]string
	if err := json.Unmarshal([]byte(body), &payload); err != nil || payload["error"] == "" {
		t.Errorf("%s %s body = %q, want {\"error\": ...}", method, path, body)
	}
}

// The reported defect: a mistyped URL under /v1/ (here, the agent installer)
// answered the panel page instead of a 404, so `curl ... | sudo bash` fed HTML
// to bash. Every unknown /v1/ path is an API 404, with or without a session and
// before or after setup; registered routes, authentication and the panel
// outside /v1/ keep their behaviour.
func TestUnknownAPIPathsAnswer404NotThePanel(t *testing.T) {
	for _, setup := range []bool{false, true} {
		t.Run(map[bool]string{false: "configured", true: "setup"}[setup], func(t *testing.T) {
			dataDir := t.TempDir()
			store := hubauth.NewLocalStore(dataDir+"/auth/local-auth.json", dataDir+"/auth/local-auth.key")
			if !setup {
				if _, _, err := store.Initialize(testOperatorPassword); err != nil {
					t.Fatal(err)
				}
			}
			h, err := newHubWithOptions(dataDir, store, hubOptions{agentKitDir: writeAgentKit(t)})
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			handler := newServerHandler(h.handler, websecurity.Config{}, h.auth.HasSession)
			serve := func(method, path string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
				return rec
			}

			for _, path := range unknownAPIPaths {
				for _, method := range []string{http.MethodGet, http.MethodHead, http.MethodPost} {
					assertAPINotFound(t, method, path, serve(method, path), true)
				}
			}

			// The installer itself is untouched.
			if rec := serve(http.MethodGet, agentkit.InstallerPath); rec.Code != http.StatusOK || rec.Body.String() != "install.sh" {
				t.Errorf("GET %s = %d %q, want 200 with the script", agentkit.InstallerPath, rec.Code, rec.Body.String())
			}
			// A known route keeps its own answer: a protected route without
			// credentials is still refused as before, never a 404.
			wantProtected := http.StatusUnauthorized
			if setup {
				wantProtected = http.StatusServiceUnavailable
			}
			for _, path := range []string{"/v1/summary", "/v1/hosts", "/v1/devices"} {
				if rec := serve(http.MethodGet, path); rec.Code != wantProtected {
					t.Errorf("GET %s = %d, want %d", path, rec.Code, wantProtected)
				}
			}
			// Paths outside /v1/ keep the panel's behaviour: without a session
			// the panel sends the browser to sign in (or to setup).
			wantPanel := "/auth/login"
			if setup {
				wantPanel = "/auth/setup"
			}
			for _, path := range []string{"/", "/?view=events&host_id=web-1", "/v1", "/somewhere/else"} {
				rec := serve(http.MethodGet, path)
				if rec.Code != http.StatusFound || !strings.HasPrefix(rec.Header().Get("Location"), wantPanel) {
					t.Errorf("GET %s = %d Location %q, want 302 to %s", path, rec.Code, rec.Header().Get("Location"), wantPanel)
				}
			}
		})
	}
}

// A wrong method on a registered /v1/ route is a JSON 405 naming the methods
// the route accepts, not the panel page and not a 404 that would hide a typo in
// the method behind one in the path.
func TestWrongMethodOnRegisteredAPIRouteAnswers405(t *testing.T) {
	dataDir := t.TempDir()
	store := hubauth.NewLocalStore(dataDir+"/auth/local-auth.json", dataDir+"/auth/local-auth.key")
	if _, _, err := store.Initialize(testOperatorPassword); err != nil {
		t.Fatal(err)
	}
	h, err := newHubWithOptions(dataDir, store, hubOptions{agentKitDir: writeAgentKit(t)})
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	handler := newServerHandler(h.handler, websecurity.Config{}, h.auth.HasSession)

	// The kit routes answer with the kit handler's own plain-text 405, like
	// its other errors; the read API answers in its JSON format.
	for _, tc := range []struct {
		method, path, allow string
		json                bool
	}{
		{http.MethodPost, agentkit.InstallerPath, "GET, HEAD", false},
		{http.MethodDelete, agentkit.InstallerPath, "GET, HEAD", false},
		{http.MethodGet, "/v1/hosts/some-host/revoke", "POST", true},
		{http.MethodGet, "/v1/hosts/some-host/rotate", "POST", true},
		{http.MethodGet, "/v1/devices/some-device/revoke", "POST", true},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d (Location %q), want 405", tc.method, tc.path, rec.Code, rec.Header().Get("Location"))
			continue
		}
		if got := rec.Header().Get("Allow"); got != tc.allow {
			t.Errorf("%s %s Allow = %q, want %q", tc.method, tc.path, got, tc.allow)
		}
		body, _ := io.ReadAll(rec.Body)
		if strings.Contains(strings.ToLower(string(body)), "<html") {
			t.Errorf("%s %s answered the panel page: %q", tc.method, tc.path, body)
		}
		if !tc.json {
			continue
		}
		var payload map[string]string
		if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") || json.Unmarshal(body, &payload) != nil || payload["error"] == "" {
			t.Errorf("%s %s = %q %q, want a JSON error", tc.method, tc.path, rec.Header().Get("Content-Type"), body)
		}
	}
}

// With a session the panel is served, yet an unknown /v1/ path is still an API
// 404 and never the dashboard or a plain-text error.
func TestUnknownAPIPathsAnswer404WithASession(t *testing.T) {
	_, baseURL, client := newSignedInHub(t)
	for _, path := range []string{"/v1/agent/nope", "/v1/does-not-exist"} {
		response, err := client.Get(baseURL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		rec := httptest.NewRecorder()
		for k, v := range response.Header {
			rec.Header()[k] = v
		}
		rec.WriteHeader(response.StatusCode)
		rec.Body.Write(body)
		// serveHub mounts the hub without the security middleware, so the
		// headers are checked by the test above, not here.
		assertAPINotFound(t, http.MethodGet, path, rec, false)
	}
	response, err := client.Get(baseURL + "/?view=logs")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != http.StatusOK || !strings.Contains(strings.ToLower(string(body)), "<!doctype html") {
		t.Errorf("GET /?view=logs with a session = %d, want the panel", response.StatusCode)
	}
}
