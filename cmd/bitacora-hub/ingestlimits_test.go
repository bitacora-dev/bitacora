package main

import "testing"

// TestProductionIngestIsThrottledBeforeAndAfterAuthentication is the wiring
// regression test for SEC-06 part 1: the per-token limiter and the
// failed-authentication throttle were never set on the production ingest
// server.
func TestProductionIngestIsThrottledBeforeAndAfterAuthentication(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()
	if h.ingest == nil {
		t.Fatal("hub does not expose its ingest server")
	}
	if h.ingest.Limiter == nil {
		t.Fatal("production ingest has no per-token rate limiter")
	}
	if h.ingest.FailedAuth == nil || h.ingest.ClientAddr == nil {
		t.Fatal("production ingest has no failed-authentication throttle keyed by the trusted client address")
	}
	// An agent that was offline and now backfills sends batches back to back:
	// the limiter must let a long catch-up through.
	for i := range ingestBurst {
		if !h.ingest.Limiter.Allow("host-a") {
			t.Fatalf("request %d of a backfill burst was throttled", i+1)
		}
	}
}
