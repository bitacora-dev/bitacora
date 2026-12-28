package main

import (
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
	"github.com/bitacora-dev/bitacora/internal/hubpipeline"
)

// testOperatorPassword initializes the credential newHub creates. It is a
// test fixture, never a default: production has no credential until setup.
const testOperatorPassword = "test-operator-password"

// newHub builds a hub that is past ADR-0025 setup: it carries an initialized
// local credential under dataDir, so device tokens and the dashboard behave as
// on a configured installation. Rebuilding on the same dataDir reuses it.
func newHub(dataDir string, pipelineConfig ...hubpipeline.Config) (*hub, error) {
	store := hubauth.NewLocalStore(filepath.Join(dataDir, "auth", "local-auth.json"), filepath.Join(dataDir, "auth", "local-auth.key"))
	if !store.Initialized() {
		if _, _, err := store.Initialize(testOperatorPassword); err != nil {
			return nil, err
		}
	}
	return newHubWithLocalAuth(dataDir, store, pipelineConfig...)
}

// newSetupModeHub builds a hub with no login source at all: the fail-closed
// state of a fresh installation.
func newSetupModeHub(dataDir string) (*hub, *hubauth.LocalStore, error) {
	store := hubauth.NewLocalStore(filepath.Join(dataDir, "auth", "local-auth.json"), filepath.Join(dataDir, "auth", "local-auth.key"))
	h, err := newHubWithLocalAuth(dataDir, store)
	return h, store, err
}

// newSignedInHub serves a hub that is past setup and returns a client that
// holds a real local session, signed in with a genuine TOTP code. It is what
// a person in the web UI looks like to the hub.
func newSignedInHub(t *testing.T) (h *hub, baseURL string, client *http.Client) {
	t.Helper()
	t.Setenv(hubauth.EnvInsecureCookies, "true")

	dataDir := t.TempDir()
	store := hubauth.NewLocalStore(filepath.Join(dataDir, "auth", "local-auth.json"), filepath.Join(dataDir, "auth", "local-auth.key"))
	secret, _, err := store.Initialize(testOperatorPassword)
	if err != nil {
		t.Fatalf("Initialize: %v", err)
	}
	h, err = newHubWithLocalAuth(dataDir, store)
	if err != nil {
		t.Fatalf("newHubWithLocalAuth: %v", err)
	}
	t.Cleanup(func() { h.Close() })
	baseURL = serveHub(t, h)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	client = &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	body, err := json.Marshal(map[string]string{"password": testOperatorPassword, "totp": totpCode(t, secret, time.Now())})
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Post(baseURL+"/auth/local/login", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("POST /auth/local/login: %v", err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("login status = %d, want %d", response.StatusCode, http.StatusOK)
	}
	return h, baseURL, client
}
