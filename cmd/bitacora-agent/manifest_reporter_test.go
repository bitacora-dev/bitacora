package main

import (
	"bytes"
	"context"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
)

func TestNewManifestReporterIsNilWithoutAHub(t *testing.T) {
	if r := newManifestReporter(capabilities.Manifest{}, config{}, log.New(&bytes.Buffer{}, "", 0)); r != nil {
		t.Fatalf("reporter built without a hub URL: %+v", r)
	}
}

// A hub that is not ready when the agent starts gets the manifest once it
// is: the agent does not give up after the first failure.
func TestManifestReporterDeliversAfterTheHubComesUp(t *testing.T) {
	var calls atomic.Int32
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != capabilities.ManifestPath || r.Header.Get("Authorization") != "Bearer agent-token" {
			t.Errorf("unexpected request %s with auth %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hub.Close()

	var logs bytes.Buffer
	r := newManifestReporter(capabilities.Manifest{HostID: "host-a"}, config{hubURL: hub.URL, token: "agent-token"}, log.New(&logs, "", 0))
	if r == nil {
		t.Fatal("no reporter built for a configured hub")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Wait = func(ctx context.Context, d time.Duration) bool {
		if calls.Load() >= 2 {
			cancel()
			return false
		}
		return true
	}
	r.Run(ctx)

	if calls.Load() != 2 {
		t.Fatalf("manifest sent %d times, want 2", calls.Load())
	}
	if got := logs.String(); strings.Count(got, "\n") != 2 || !strings.Contains(got, "503") || !strings.Contains(got, "delivered") {
		t.Fatalf("agent log = %q, want one failure line and one delivered line", got)
	}
}
