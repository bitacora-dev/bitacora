package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/transport"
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

// postRawManifest sends body to /v1/manifest through the hub's real routing
// and returns the status and the response text.
func postRawManifest(t *testing.T, baseURL, token string, body []byte) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+capabilities.ManifestPath, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", capabilities.ManifestPath, err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, string(text)
}

func manifestJSON(t *testing.T, hostID, hostname, agentVersion string, caps any) []byte {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"host_id":       hostID,
		"hostname":      hostname,
		"agent_version": agentVersion,
		"capabilities":  caps,
	})
	if err != nil {
		t.Fatalf("encoding manifest: %v", err)
	}
	return body
}

// TestManifestRouteRejectsHostileIdentityValues: hostname and agent_version
// are served to every panel load (GET /v1/hosts, /v1/fleet), so the hub
// refuses values no real agent sends instead of storing them as sent. The
// rejection text is fixed: nothing the agent sent is echoed back.
func TestManifestRouteRejectsHostileIdentityValues(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()
	if err := h.tokens.AddToken("host-a", "agent-token-a"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	baseURL := serveHubListener(t, h)

	const marker = "zz-marker"
	for _, tc := range []struct {
		name string
		body []byte
	}{
		{"hostname over 253 bytes", manifestJSON(t, "host-a", strings.Repeat("a", 254), "1.2.3", nil)},
		{"multi-megabyte hostname", manifestJSON(t, "host-a", strings.Repeat("b", 3<<20), "1.2.3", nil)},
		{"agent_version over 64 bytes", manifestJSON(t, "host-a", "web-01", strings.Repeat("1", 65), nil)},
		{"control character in hostname", manifestJSON(t, "host-a", marker+"\x1b[31mweb-01", "1.2.3", nil)},
		{"newline in agent_version", manifestJSON(t, "host-a", "web-01", marker+"\n1.2.3", nil)},
		{"C1 control in hostname", manifestJSON(t, "host-a", marker+"\u0085web-01", "1.2.3", nil)},
		{"bidi override in hostname", manifestJSON(t, "host-a", marker+"\u202eweb-01", "1.2.3", nil)},
		{"bidi isolate in agent_version", manifestJSON(t, "host-a", "web-01", marker+"\u20661.2.3", nil)},
		{"zero-width space in hostname", manifestJSON(t, "host-a", marker+"web\u200b-01", "1.2.3", nil)},
		{"byte order mark in hostname", manifestJSON(t, "host-a", marker+"\ufeffweb-01", "1.2.3", nil)},
		{"line separator in hostname", manifestJSON(t, "host-a", marker+"\u2028web-01", "1.2.3", nil)},
		{"invalid UTF-8 in hostname", []byte(`{"host_id":"host-a","hostname":"web-` + "\xff\xfe" + `01","agent_version":"1.2.3"}`)},
		{"lone surrogate escape in hostname", []byte(`{"host_id":"host-a","hostname":"web-\ud800-01","agent_version":"1.2.3"}`)},
		// Values that render as a blank or invisible label in the panel.
		{"spaces-only hostname", manifestJSON(t, "host-a", "   ", "1.2.3", nil)},
		{"spaces-only agent_version", manifestJSON(t, "host-a", "web-01", "  ", nil)},
		{"no-break space hostname", manifestJSON(t, "host-a", "\u00a0", "1.2.3", nil)},
		{"no-break space inside hostname", manifestJSON(t, "host-a", marker+"web\u00a0-01", "1.2.3", nil)},
		{"em space inside agent_version", manifestJSON(t, "host-a", "web-01", marker+"1.2\u20033", nil)},
		{"ideographic space hostname", manifestJSON(t, "host-a", "\u3000", "1.2.3", nil)},
		{"Hangul filler hostname", manifestJSON(t, "host-a", "\u3164", "1.2.3", nil)},
		{"halfwidth Hangul filler hostname", manifestJSON(t, "host-a", "\uffa0", "1.2.3", nil)},
		{"Hangul choseong filler hostname", manifestJSON(t, "host-a", "\u115f", "1.2.3", nil)},
		{"Hangul jungseong filler hostname", manifestJSON(t, "host-a", "\u1160", "1.2.3", nil)},
		{"braille blank hostname", manifestJSON(t, "host-a", "\u2800", "1.2.3", nil)},
		{"braille blank inside agent_version", manifestJSON(t, "host-a", "web-01", marker+"1.2.3\u2800", nil)},
		{"private use hostname", manifestJSON(t, "host-a", "\ue000", "1.2.3", nil)},
		{"supplementary private use in hostname", manifestJSON(t, "host-a", marker+"web-01\U000f0000", "1.2.3", nil)},
		{"unassigned code point in hostname", manifestJSON(t, "host-a", marker+"web-01\u0378", "1.2.3", nil)},
		{"noncharacter in agent_version", manifestJSON(t, "host-a", "web-01", marker+"1.2.3\ufffe", nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, text := postRawManifest(t, baseURL, "agent-token-a", tc.body)
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d (%q), want 400", status, text)
			}
			if strings.Contains(text, marker) || strings.Contains(text, "web-") || len(text) > 200 {
				t.Fatalf("rejection echoes what the agent sent: %q", text)
			}
		})
	}

	hosts := listHosts(t, baseURL, pairDevice(t, h.devices))
	if entry, ok := hosts["host-a"]; ok && (entry.Hostname != "" || entry.AgentVersion != "") {
		t.Fatalf("a hostile manifest was stored: hostname %d bytes, agent_version %d bytes", len(entry.Hostname), len(entry.AgentVersion))
	}
}

// TestManifestRouteAcceptsRealisticIdentityValues keeps the bounds from
// refusing what real agents send: a 253-byte FQDN, a non-ASCII hostname
// and a pre-release version string.
func TestManifestRouteAcceptsRealisticIdentityValues(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()
	if err := h.tokens.AddToken("host-a", "agent-token-a"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	baseURL := serveHubListener(t, h)

	for _, tc := range []struct{ hostname, version string }{
		{strings.Repeat("a", 253), strings.Repeat("9", 64)},
		{"estación-01.example.net", "0.9.0-rc.1+build.7"},
		// One plain ASCII space inside the value is a visible gap between
		// visible characters, so it stays allowed in both fields.
		{"web 01", "1.2.3"},
		{"web-02", "1.2.3 beta"},
	} {
		status, text := postRawManifest(t, baseURL, "agent-token-a", manifestJSON(t, "host-a", tc.hostname, tc.version, nil))
		if status != http.StatusNoContent {
			t.Fatalf("hostname %q: status = %d (%q), want 204", tc.hostname, status, text)
		}
		entry := listHosts(t, baseURL, pairDevice(t, h.devices))["host-a"]
		if entry.Hostname != tc.hostname || entry.AgentVersion != tc.version {
			t.Fatalf("stored %q/%q, want %q/%q", entry.Hostname, entry.AgentVersion, tc.hostname, tc.version)
		}
	}
}

// TestManifestRouteBoundsTheCapabilityObject: the capability object is
// stored and read back by the CPU consumers panel (ADR-0033), so its size
// and entry count are bounded like the identity fields.
func TestManifestRouteBoundsTheCapabilityObject(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()
	if err := h.tokens.AddToken("host-a", "agent-token-a"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	baseURL := serveHubListener(t, h)

	tooMany := map[string]any{}
	for i := 0; i <= transport.MaxManifestCapabilities; i++ {
		tooMany[fmt.Sprintf("cap.%03d", i)] = map[string]any{"available": false}
	}
	tooBig := map[string]any{"cpu.consumers": map[string]any{
		"available": false,
		"reason":    strings.Repeat("r", transport.MaxManifestCapabilitiesBytes),
	}}
	for name, caps := range map[string]any{"too many entries": tooMany, "too many bytes": tooBig} {
		t.Run(name, func(t *testing.T) {
			status, text := postRawManifest(t, baseURL, "agent-token-a", manifestJSON(t, "host-a", "web-01", "1.2.3", caps))
			if status != http.StatusBadRequest {
				t.Fatalf("status = %d (%q), want 400", status, text)
			}
		})
	}
	getter, ok := h.ingest.Manifests.(interface {
		GetHostCapabilities(context.Context, string) ([]byte, bool, error)
	})
	if !ok {
		t.Fatal("the hub's manifest store cannot read capabilities back")
	}
	if _, ok, err := getter.GetHostCapabilities(context.Background(), "host-a"); err != nil || ok {
		t.Fatalf("an oversized capability object was stored (ok=%v, err=%v)", ok, err)
	}

	// Every capability the agent can declare, with long details, fits.
	all := map[string]any{}
	for _, c := range capabilities.All {
		all[string(c)] = map[string]any{"available": false, "detail": strings.Repeat("d", 200), "reason": strings.Repeat("r", 200)}
	}
	if status, text := postRawManifest(t, baseURL, "agent-token-a", manifestJSON(t, "host-a", "web-01", "1.2.3", all)); status != http.StatusNoContent {
		t.Fatalf("a realistic capability object was refused: %d (%q)", status, text)
	}
}

// TestManifestRouteAnswers413ForAnOversizedBody: a body over the configured
// limit gets the same status as an oversized ingest batch.
func TestManifestRouteAnswers413ForAnOversizedBody(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()
	if err := h.tokens.AddToken("host-a", "agent-token-a"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	baseURL := serveHubListener(t, h)

	body := manifestJSON(t, "host-a", "web-01", "1.2.3", map[string]any{"pad": strings.Repeat("p", transport.DefaultMaxBodyBytes)})
	status, text := postRawManifest(t, baseURL, "agent-token-a", body)
	if status != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d (%q), want 413", status, text)
	}
}

// TestManifestRouteCountsDuplicateCapabilityKeys: the entry cap counts the
// keys as sent, not the map they decode into, so repeating one key 200
// times cannot slip past MaxManifestCapabilities.
func TestManifestRouteCountsDuplicateCapabilityKeys(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()
	if err := h.tokens.AddToken("host-a", "agent-token-a"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	baseURL := serveHubListener(t, h)

	entries := make([]string, 200)
	for i := range entries {
		entries[i] = `"cpu.consumers":{"available":false}`
	}
	body := []byte(`{"host_id":"host-a","hostname":"web-01","agent_version":"1.2.3","capabilities":{` + strings.Join(entries, ",") + `}}`)
	status, text := postRawManifest(t, baseURL, "agent-token-a", body)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d (%q), want 400 for 200 duplicate capability keys", status, text)
	}
}
