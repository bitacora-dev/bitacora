package docker

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestMetadataClient_Images_FiltersDanglingAndUnpulledImages(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/images/json" {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode([]imageListEntry{
			{RepoTags: []string{"nginx:1.25"}, RepoDigests: []string{"nginx@sha256:aaaa"}},
			{RepoTags: []string{"<none>:<none>"}, RepoDigests: nil},   // dangling
			{RepoTags: []string{"local/built:dev"}, RepoDigests: nil}, // built locally, never pulled
			{RepoTags: []string{"grafana/grafana:10.0"}, RepoDigests: []string{"grafana/grafana@sha256:bbbb"}},
		})
	}))
	defer server.Close()

	images, err := NewMetadataClient(server.URL).Images(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(images) != 2 {
		t.Fatalf("expected 2 comparable images, got %d: %+v", len(images), images)
	}

	byTag := map[string]string{}
	for _, img := range images {
		byTag[img.RepoTag] = img.RepoDigest
	}
	if byTag["nginx:1.25"] != "sha256:aaaa" {
		t.Fatalf("unexpected nginx digest: %+v", byTag)
	}
	if byTag["grafana/grafana:10.0"] != "sha256:bbbb" {
		t.Fatalf("unexpected grafana digest: %+v", byTag)
	}
}

func TestMetadataClient_Images_ProxyDownReturnsError(t *testing.T) {
	_, err := NewMetadataClient("http://127.0.0.1:1").Images(context.Background())
	if err == nil {
		t.Fatal("expected an error when the metadata proxy is unreachable")
	}
}

// healthFromStatus is the one piece of string reading in this collector,
// so it gets pinned against Docker's real status lines — including the
// ones that carry a parenthesis for some other reason.
func TestHealthFromStatus(t *testing.T) {
	for _, tc := range []struct {
		status string
		want   ContainerHealth
	}{
		{"Up 2 hours (healthy)", HealthHealthy},
		{"Up 10 minutes (unhealthy)", HealthUnhealthy},
		{"Up 5 seconds (health: starting)", HealthStarting},
		// No healthcheck defined: an absence, never "healthy".
		{"Up 3 hours", ""},
		{"Created", ""},
		{"Restarting (1) 4 seconds ago", ""},
		// The exit code is not a health verdict. Reading this
		// parenthesis as one is the specific mistake being guarded.
		{"Exited (0) 2 days ago", ""},
		{"Exited (137) 1 minute ago", ""},
		{"Up 2 days (Paused)", ""},
		{"", ""},
	} {
		if got := healthFromStatus(tc.status); got != tc.want {
			t.Errorf("healthFromStatus(%q) = %q, want %q", tc.status, got, tc.want)
		}
	}
}

func TestMetadataClient_Containers_AsksForStoppedContainersAndReadsTheirStartTimes(t *testing.T) {
	var gotQuery, gotMethod string
	inspected := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/json":
			gotQuery, gotMethod = r.URL.RawQuery, r.Method
			_ = json.NewEncoder(w).Encode([]containerListEntry{
				{ID: "aaaaaaaaaaaaaaaaaaaa", Names: []string{"/web", "/web-alias"}, State: "running", Status: "Up 1 hour", Image: "nginx:1.25"},
				{ID: "bbbbbbbbbbbbbbbbbbbb", Names: []string{"/old"}, State: "exited", Status: "Exited (0) 3 days ago"},
				{ID: "", Names: []string{"/nameless"}, State: "running"}, // no id: unusable, dropped
			})
		case "/containers/aaaaaaaaaaaaaaaaaaaa/json":
			if r.Method == http.MethodGet {
				inspected <- "web"
			}
			_, _ = w.Write([]byte(`{"State":{"StartedAt":"2025-11-24T16:30:00.123456789Z","Health":{"Status":"healthy"}}}`))
		case "/containers/bbbbbbbbbbbbbbbbbbbb/json":
			if r.Method == http.MethodGet {
				inspected <- "old"
			}
			_, _ = w.Write([]byte(`{"State":{"StartedAt":"2025-11-21T12:00:00Z"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	containers, err := NewMetadataClient(server.URL).Containers(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if gotMethod != http.MethodGet {
		t.Fatalf("the proxy must only be read from, got %s", gotMethod)
	}
	if gotQuery != "all=true" {
		t.Fatalf("expected all=true so stopped containers are listed, got %q", gotQuery)
	}
	if len(containers) != 2 {
		t.Fatalf("expected the two usable containers, got %d: %+v", len(containers), containers)
	}

	// Docker prefixes every name with "/" and can report several; the
	// first is the primary one.
	if containers[0].Name != "web" {
		t.Fatalf("expected the primary name without its slash, got %q", containers[0].Name)
	}
	if containers[0].State != StateRunning || containers[0].Image != "nginx:1.25" {
		t.Fatalf("unexpected first container: %+v", containers[0])
	}
	if got := containers[0].StartedAt; !got.Equal(time.Date(2025, 11, 24, 16, 30, 0, 123456789, time.UTC)) {
		t.Fatalf("expected the actual UTC start instant, got %v", got)
	}
	if containers[1].State != StateExited {
		t.Fatalf("expected the stopped container reported as exited, got %+v", containers[1])
	}
	gotInspections := map[string]bool{}
	for range 2 {
		gotInspections[<-inspected] = true
	}
	if !gotInspections["web"] || !gotInspections["old"] {
		t.Fatalf("each listed container must be inspected with a read-only GET, got %+v", gotInspections)
	}
	if containers[0].Health != HealthHealthy {
		t.Fatalf("expected inspect health to be emitted, got %q", containers[0].Health)
	}
}

// An unknown state travels through unchanged rather than being rewritten
// into one this version happens to know.
func TestMetadataClient_Containers_PassesAnUnknownStateThrough(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]containerListEntry{
			{ID: "aaaaaaaaaaaaaaaaaaaa", Names: []string{"/odd"}, State: "something_a_future_docker_reports"},
		})
	}))
	defer server.Close()

	containers, err := NewMetadataClient(server.URL).Containers(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if containers[0].State != ContainerState("something_a_future_docker_reports") {
		t.Fatalf("expected the unknown state carried through, got %q", containers[0].State)
	}
}

func TestMetadataClient_Containers_ProxyErrorsAreErrors(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "forbidden", http.StatusForbidden)
	}))
	defer refusing.Close()

	if _, err := NewMetadataClient(refusing.URL).Containers(context.Background()); err == nil {
		t.Fatal("expected a proxy refusing the container list to be an error, not an empty list")
	}
	if _, err := NewMetadataClient("http://127.0.0.1:1").Containers(context.Background()); err == nil {
		t.Fatal("expected an error when the metadata proxy is unreachable")
	}
}

func inspectServer(t *testing.T, inspect http.HandlerFunc) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/containers/json" {
			_ = json.NewEncoder(w).Encode([]containerListEntry{
				{ID: "aaaaaaaaaaaaaaaaaaaa", Names: []string{"/web"}, State: "running", Status: "Up 1 hour"},
				{ID: "bbbbbbbbbbbbbbbbbbbb", Names: []string{"/db"}, State: "running", Status: "Up 1 hour"},
			})
			return
		}
		inspect(w, r)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestMetadataClient_Containers_OversizedInspectBodyIsIgnored(t *testing.T) {
	server := inspectServer(t, func(w http.ResponseWriter, r *http.Request) {
		// Valid JSON that would decode if the body were unbounded.
		_, _ = w.Write([]byte(`{"State":{"StartedAt":"2025-11-24T16:30:00Z"},"Pad":"`))
		_, _ = w.Write([]byte(strings.Repeat("x", maxInspectResponseBytes+1024)))
		_, _ = w.Write([]byte(`"}`))
	})

	containers, err := NewMetadataClient(server.URL).Containers(context.Background())
	if err != nil {
		t.Fatalf("an oversized inspect body must not fail the list: %v", err)
	}
	if len(containers) != 2 {
		t.Fatalf("expected both containers listed, got %d", len(containers))
	}
	for _, c := range containers {
		if !c.StartedAt.IsZero() {
			t.Fatalf("an oversized inspect must leave StartedAt absent, got %v for %s", c.StartedAt, c.Name)
		}
	}
}

func TestMetadataClient_Containers_PartialInspectFailureKeepsEveryContainer(t *testing.T) {
	server := inspectServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/containers/aaaaaaaaaaaaaaaaaaaa/json" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(`{"State":{"StartedAt":"2025-11-24T16:30:00Z"}}`))
	})

	containers, err := NewMetadataClient(server.URL).Containers(context.Background())
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(containers) != 2 {
		t.Fatalf("a failed inspection must not drop a container, got %d", len(containers))
	}
	if !containers[0].StartedAt.IsZero() {
		t.Fatalf("the failed inspection must leave StartedAt absent, got %v", containers[0].StartedAt)
	}
	if containers[1].StartedAt.IsZero() {
		t.Fatal("the healthy inspection must still be applied")
	}
}

func TestMetadataClient_Containers_ContextExpiringMidInspectIsAnError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := inspectServer(t, func(w http.ResponseWriter, r *http.Request) {
		cancel() // the deadline hits while inspections are in flight
		<-r.Context().Done()
	})

	containers, err := NewMetadataClient(server.URL).Containers(ctx)
	if err == nil {
		t.Fatalf("a context that expired mid-inspect must not yield a finished list, got %+v", containers)
	}
	if containers != nil {
		t.Fatalf("expected no partial list, got %+v", containers)
	}
}

func TestMetadataClient_Containers_OversizedListBodyIsAnError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"Id":"aaaaaaaaaaaaaaaaaaaa","Image":"`))
		_, _ = w.Write([]byte(strings.Repeat("x", maxListResponseBytes+1024)))
		_, _ = w.Write([]byte(`"}]`))
	}))
	defer server.Close()

	containers, err := NewMetadataClient(server.URL).Containers(context.Background())
	if err == nil {
		t.Fatalf("an oversized list body must be an error, got %d containers", len(containers))
	}
}
