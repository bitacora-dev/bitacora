package main

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/websecurity"
)

// TestH2CUpgradeBodyIsBoundedBeforeAnyHandlerRuns is the regression test for
// the pre-authentication read in golang.org/x/net/http2/h2c: a request that
// carries the h2c upgrade headers has its whole body read into memory before
// the wrapped handler (and therefore any authentication) runs.
func TestH2CUpgradeBodyIsBoundedBeforeAnyHandlerRuns(t *testing.T) {
	reached := false
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = true
		_, _ = io.Copy(io.Discard, r.Body)
	})
	srv := httptest.NewServer(newServerHandler(app, websecurity.Config{}, func(*http.Request) bool { return false }))
	defer srv.Close()

	body := bytes.Repeat([]byte("a"), 8<<20) // above the 4 MiB ingest cap
	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/ingest", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade, HTTP2-Settings")
	req.Header.Set("Upgrade", "h2c")
	req.Header.Set("HTTP2-Settings", "AAMAAABkAAQAoAAAAAIAAAAA")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		// The server may close the connection once it refuses the body.
		t.Logf("request failed (acceptable once refused): %v", err)
	} else {
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusRequestEntityTooLarge)
		}
	}
	if reached {
		t.Fatal("an oversized h2c upgrade request reached the application")
	}
}

// TestH2CPriorKnowledgeStillServesIngestSizedBodies guards the agent's real
// path: it speaks h2c with prior knowledge, which never goes through the
// upgrade read, and sends bodies up to the 4 MiB ingest cap.
func TestH2CPriorKnowledgeStillServesIngestSizedBodies(t *testing.T) {
	var got int
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		got = int(n)
	})
	srv := httptest.NewServer(newServerHandler(app, websecurity.Config{}, func(*http.Request) bool { return false }))
	defer srv.Close()

	client := newPriorKnowledgeClient()
	body := bytes.Repeat([]byte("a"), 4<<20)
	resp, err := client.Post(srv.URL+"/v1/ingest", "application/octet-stream", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("h2c prior-knowledge request: %v", err)
	}
	defer resp.Body.Close()
	if resp.ProtoMajor != 2 || got != len(body) {
		t.Fatalf("proto = %s, handler read %d bytes, want HTTP/2 and %d", resp.Proto, got, len(body))
	}
}

// An upgrade body well under the ingest cap but over the upgrade cap is
// refused too: nothing legitimate sends a body with an upgrade.
func TestH2CUpgradeBodyAboveTheUpgradeCapIsRefused(t *testing.T) {
	app := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	srv := httptest.NewServer(newServerHandler(app, websecurity.Config{}, func(*http.Request) bool { return false }))
	defer srv.Close()

	req, err := http.NewRequest(http.MethodPost, srv.URL+"/v1/ingest", bytes.NewReader(bytes.Repeat([]byte("a"), 1<<20)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade, HTTP2-Settings")
	req.Header.Set("Upgrade", "h2c")
	req.Header.Set("HTTP2-Settings", "AAMAAABkAAQAoAAAAAIAAAAA")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want %d", resp.StatusCode, http.StatusRequestEntityTooLarge)
	}
}
