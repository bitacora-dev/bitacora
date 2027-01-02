package main

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/transport"
)

// TestHubMountsEveryAgentRoute is the hub half of the guard against a path
// transport.Server serves but the hub never mounts (the /v1/manifest bug):
// every agent route, and every path an agent-side client posts to, must be
// routed by the hub's own mux to that exact pattern, never fall through to
// the read API at "/".
func TestHubMountsEveryAgentRoute(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()
	mux, ok := h.handler.(*http.ServeMux)
	if !ok {
		t.Fatalf("hub handler is %T, want *http.ServeMux", h.handler)
	}

	// The paths the agent's own clients use. A new agent-side client path
	// belongs here as well.
	agentClientPaths := []string{
		transport.IngestPath,       // transport.Client.Send
		transport.PackageClaimPath, // transport.Client.ClaimPackageOrder
		capabilities.ManifestPath,  // capabilities.Client.Send
	}
	routes := transport.AgentRoutes()
	for _, path := range agentClientPaths {
		if !slices.Contains(routes, path) {
			t.Errorf("agent client posts to %s, which transport.AgentRoutes does not serve", path)
		}
	}
	for _, path := range routes {
		if _, pattern := mux.Handler(httptest.NewRequest(http.MethodPost, path, nil)); pattern != path {
			t.Errorf("POST %s is routed to %q by the hub, want %q", path, pattern, path)
		}
	}
}
