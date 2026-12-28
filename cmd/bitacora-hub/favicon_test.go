package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
)

func TestPublicIconsDoNotExposeProtectedRoutes(t *testing.T) {
	for _, setup := range []bool{false, true} {
		t.Run(map[bool]string{false: "configured", true: "setup"}[setup], func(t *testing.T) {
			var h *hub
			var err error
			if setup {
				h, _, err = newSetupModeHub(t.TempDir())
			} else {
				store := hubauth.NewLocalStore(t.TempDir()+"/auth.json", t.TempDir()+"/auth.key")
				if _, _, err = store.Initialize("password"); err != nil {
					t.Fatal(err)
				}
				h, err = newHubWithLocalAuth(t.TempDir(), store)
			}
			if err != nil {
				t.Fatal(err)
			}
			defer h.Close()
			for path, wantType := range map[string]string{
				"/favicon.ico": "image/x-icon", "/favicon-32.png": "image/png", "/icon-180.png": "image/png", "/icon-192.png": "image/png", "/icon-512.png": "image/png", "/manifest.webmanifest": "application/manifest+json",
			} {
				t.Run(path, func(t *testing.T) {
					rec := httptest.NewRecorder()
					h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
					if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), wantType) {
						t.Errorf("GET %s = %d %q, want 200 %s", path, rec.Code, rec.Header().Get("Content-Type"), wantType)
					}
					if rec.Header().Get("Cache-Control") == "" {
						t.Error("missing Cache-Control")
					}
				})
			}
			for _, path := range []string{"/", "/v1/hosts", "/v1/events", "/favicon-32.png/extra", "/icon-other.png"} {
				rec := httptest.NewRecorder()
				h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code < 300 {
					t.Errorf("GET %s = %d without a session", path, rec.Code)
				}
			}
			for _, path := range []string{"/auth/login", "/auth/setup"} {
				rec := httptest.NewRecorder()
				h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `href="/favicon.ico"`) || !strings.Contains(rec.Body.String(), `href="/favicon-32.png"`) {
					t.Errorf("GET %s does not declare the favicon set", path)
				}
			}
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/favicon.ico", nil))
			if rec.Code < 300 {
				t.Errorf("POST /favicon.ico = %d without a session", rec.Code)
			}
		})
	}
}
