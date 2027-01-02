package transport

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// TestHandlerServesExactlyAgentRoutes is the transport half of the guard
// against a served-but-unmounted agent path: the hub mounts AgentRoutes, so
// every route Handler serves must be listed there, and nothing else may be
// served.
func TestHandlerServesExactlyAgentRoutes(t *testing.T) {
	srv := &Server{}
	served := make([]string, 0, len(srv.routes()))
	for path := range srv.routes() {
		served = append(served, path)
	}
	slices.Sort(served)
	listed := slices.Sorted(slices.Values(AgentRoutes()))
	if !slices.Equal(served, listed) {
		t.Fatalf("Handler serves %v but AgentRoutes lists %v", served, listed)
	}

	mux, ok := srv.Handler().(*http.ServeMux)
	if !ok {
		t.Fatalf("Handler is %T, want *http.ServeMux", srv.Handler())
	}
	for _, path := range listed {
		if _, pattern := mux.Handler(httptest.NewRequest(http.MethodPost, path, nil)); pattern != path {
			t.Errorf("POST %s matched pattern %q, want %q", path, pattern, path)
		}
	}
	if _, pattern := mux.Handler(httptest.NewRequest(http.MethodPost, "/v1/not-an-agent-route", nil)); pattern != "" {
		t.Errorf("an unlisted path matched pattern %q", pattern)
	}
}
