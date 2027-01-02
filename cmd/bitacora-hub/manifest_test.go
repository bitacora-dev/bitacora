package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/websecurity"
)

// serveHubListener serves h the way main does: behind newServerHandler, so
// the security middleware and h2c wrap every route exactly as in production.
func serveHubListener(t *testing.T, h *hub) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	httpSrv := &http.Server{Handler: newServerHandler(h.handler, websecurity.Config{}, h.auth.HasSession)}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	})
	return "http://" + ln.Addr().String()
}

func testManifest(hostID string) capabilities.Manifest {
	return capabilities.Manifest{
		HostID:       hostID,
		Hostname:     "web-01.example.net",
		ReportedAt:   time.Now().UTC(),
		AgentVersion: "0.0.0-test",
		OS:           capabilities.OSInfo{Family: "linux", Arch: "amd64"},
	}
}

// TestManifestReachesHubThroughRealRouting is the regression test for the
// manifest never reaching the hub in a real deployment: transport.Server
// registered /v1/manifest, but the hub's own mux only mounted /v1/ingest and
// /v1/package-claim, so the agent's POST fell through to the read API and
// got a 404. Unit tests of transport.Server could not see it; this test goes
// through the exact handler main serves, with the real agent client.
func TestManifestReachesHubThroughRealRouting(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()

	const hostID = "host-a"
	if err := h.tokens.AddToken(hostID, "agent-token-a"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	baseURL := serveHubListener(t, h)

	// No HTTPClient, exactly as cmd/bitacora-agent builds it.
	client := capabilities.Client{BaseURL: baseURL, Token: "agent-token-a"}
	if err := client.Send(context.Background(), testManifest(hostID)); err != nil {
		t.Fatalf("sending manifest through the hub's routing: %v", err)
	}

	hosts := listHosts(t, baseURL, pairDevice(t, h.devices))
	entry, ok := hosts[hostID]
	if !ok {
		t.Fatalf("GET /v1/hosts has no %s after its manifest: %+v", hostID, hosts)
	}
	if entry.Hostname != "web-01.example.net" || entry.AgentVersion != "0.0.0-test" {
		t.Fatalf("manifest not stored: hostname=%q agent_version=%q", entry.Hostname, entry.AgentVersion)
	}
}

// TestManifestRouteRequiresTheHostsOwnToken proves the mounted route keeps
// ADR-0008's protections: no token, a wrong token, or a valid token for
// another host never writes a manifest.
func TestManifestRouteRequiresTheHostsOwnToken(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()
	if err := h.tokens.AddToken("host-a", "agent-token-a"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	if err := h.tokens.AddToken("host-b", "agent-token-b"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	baseURL := serveHubListener(t, h)

	for _, tc := range []struct {
		name  string
		token string
		host  string
		want  string
	}{
		{"no token", "", "host-b", "401"},
		{"unknown token", "not-a-registered-token", "host-b", "401"},
		{"another host's token", "agent-token-a", "host-b", "403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := capabilities.Client{BaseURL: baseURL, Token: tc.token}
			err := client.Send(context.Background(), testManifest(tc.host))
			if err == nil || !strings.Contains(err.Error(), "status "+tc.want) {
				t.Fatalf("Send error = %v, want status %s", err, tc.want)
			}
		})
	}

	hosts := listHosts(t, baseURL, pairDevice(t, h.devices))
	if entry, ok := hosts["host-b"]; ok && (entry.Hostname != "" || entry.AgentVersion != "") {
		t.Fatalf("a rejected manifest was stored for host-b: %+v", entry)
	}
}

type listedHost struct {
	ID           string `json:"id"`
	Hostname     string `json:"hostname"`
	AgentVersion string `json:"agent_version"`
}

func listHosts(t *testing.T, baseURL, deviceToken string) map[string]listedHost {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, baseURL+"/v1/hosts", nil)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+deviceToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/hosts: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/hosts: status %d", resp.StatusCode)
	}
	var entries []listedHost
	if err := json.NewDecoder(resp.Body).Decode(&entries); err != nil {
		t.Fatalf("decoding /v1/hosts: %v", err)
	}
	hosts := make(map[string]listedHost, len(entries))
	for _, entry := range entries {
		hosts[entry.ID] = entry
	}
	return hosts
}
