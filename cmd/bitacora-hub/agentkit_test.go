package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/agentkit"
	"github.com/bitacora-dev/bitacora/internal/hubauth"
)

func writeAgentKit(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range []string{"install.sh", "linux-amd64.tar.gz", "linux-amd64.tar.gz.sha256", "SHA256SUMS"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// ADR-0032: the machine running the installer has no session and the hub may
// still be in setup mode, so the three kit routes are reachable without a
// session in both states — and nothing else under /v1/agent/ is.
func TestAgentKitRoutesAreServedWithoutASession(t *testing.T) {
	for _, setup := range []bool{false, true} {
		t.Run(map[bool]string{false: "configured", true: "setup"}[setup], func(t *testing.T) {
			dataDir := t.TempDir()
			store := hubauth.NewLocalStore(filepath.Join(dataDir, "auth", "local-auth.json"), filepath.Join(dataDir, "auth", "local-auth.key"))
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

			for _, path := range agentkit.Routes() {
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					rec := httptest.NewRecorder()
					h.handler.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
					if rec.Code != http.StatusOK {
						t.Errorf("%s %s = %d, want 200", method, path, rec.Code)
					}
					if rec.Header().Get("Content-Length") == "" {
						t.Errorf("%s %s has no Content-Length", method, path)
					}
				}
			}
			for _, path := range []string{"/v1/agent/", "/v1/agent/SHA256SUMS", "/v1/agent/install.sh/extra"} {
				rec := httptest.NewRecorder()
				h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code < 300 {
					t.Errorf("GET %s = %d, want it not served", path, rec.Code)
				}
			}
			rec := httptest.NewRecorder()
			h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, agentkit.InstallerPath, nil))
			if rec.Code < 300 {
				t.Errorf("POST %s = %d, want it refused", agentkit.InstallerPath, rec.Code)
			}
		})
	}
}

// A hub started without the kit (a local build, a deployment that does not
// start from the image) answers 404 on all three routes.
func TestAgentKitRoutesAnswer404WithoutTheKit(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, path := range agentkit.Routes() {
		rec := httptest.NewRecorder()
		h.handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}
