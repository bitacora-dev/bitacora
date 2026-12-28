package ingestreceiver

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

func TestValidationRejectionLimiter_PrunesExpiredKeys(t *testing.T) {
	var l validationRejectionLimiter
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for h := 0; h < 50; h++ {
		for i := 0; i < maxRejectionKeysPerHost; i++ {
			l.allow(fmt.Sprintf("host-%d", h), fmt.Sprintf("k%d", i), now)
		}
	}
	l.allow("fresh", "k", now.Add(2*validationRejectionInterval))
	l.mu.Lock()
	n := len(l.hosts)
	l.mu.Unlock()
	if n > 1 {
		t.Fatalf("idle hosts were not pruned: %d remain", n)
	}
}

func TestValidationRejectionLimiter_FloodingHostCannotSilenceOthers(t *testing.T) {
	var l validationRejectionLimiter
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	suppressed := 0
	for i := 0; i < maxRejectionKeysPerHost*5; i++ {
		if l.allow("noisy", fmt.Sprintf("k%d", i), now) == rejectionSuppressed {
			suppressed++
		}
	}
	if suppressed != 1 {
		t.Fatalf("want exactly one aggregated line per interval for the flooding host, got %d", suppressed)
	}
	if v := l.allow("quiet", "k0", now); v != rejectionAllow {
		t.Fatalf("another host's diagnostics were suppressed: %v", v)
	}
	l.mu.Lock()
	n := len(l.hosts["noisy"].last)
	l.mu.Unlock()
	if n > maxRejectionKeysPerHost {
		t.Fatalf("per-host table grew past its cap: %d", n)
	}
	// Next interval: the host may report again and gets a new aggregate line.
	later := now.Add(validationRejectionInterval)
	if v := l.allow("noisy", "new", later); v != rejectionAllow {
		t.Fatalf("expired keys must free budget, got %v", v)
	}
}

func TestReceiveBatch_FloodingHostEmitsAggregatedLineAndDoesNotAffectOthers(t *testing.T) {
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	events := &captureEvents{}
	r := New(newMetricStore(t), events, &captureLogs{})
	r.now = func() time.Time { return now }
	var ms []*bitacorapb.Metric
	for i := 0; i < maxRejectionKeysPerHost*3; i++ {
		ms = append(ms, validMetric(fmt.Sprintf("Bad Name %d", i), "noisy", now))
	}
	if err := r.ReceiveBatch(context.Background(), "noisy", &bitacorapb.Batch{BatchId: "b", Metrics: ms}); err != nil {
		t.Fatal(err)
	}
	if err := r.ReceiveBatch(context.Background(), "quiet", &bitacorapb.Batch{BatchId: "c",
		Metrics: []*bitacorapb.Metric{validMetric("Bad Name", "quiet", now)}}); err != nil {
		t.Fatal(err)
	}
	var noisy, aggregated, quiet int
	for _, e := range events.got {
		switch {
		case e.HostID == "quiet":
			quiet++
		case e.Attrs["data_kind"] == "suppressed":
			aggregated++
		default:
			noisy++
		}
	}
	if noisy != maxRejectionKeysPerHost || aggregated != 1 || quiet != 1 {
		t.Fatalf("noisy=%d aggregated=%d quiet=%d", noisy, aggregated, quiet)
	}
}

func TestValidationRejectionLimiter_FullHostTableEvictsLeastRecentlyActive(t *testing.T) {
	var l validationRejectionLimiter
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < maxRejectionHosts; i++ {
		l.allow(fmt.Sprintf("host-%d", i), "k", now)
	}
	// Keep host-0 active so it is not the least recently used one.
	l.allow("host-0", "k2", now)
	if v := l.allow("brand-new", "k", now); v != rejectionAllow {
		t.Fatalf("a new host must still get diagnostics when the table is full, got %v", v)
	}
	l.mu.Lock()
	n := len(l.hosts)
	_, keptActive := l.hosts["host-0"]
	_, evictedOldest := l.hosts["host-1"]
	l.mu.Unlock()
	if n > maxRejectionHosts || !keptActive || evictedOldest {
		t.Fatalf("size=%d keptActive=%v host-1 still present=%v", n, keptActive, evictedOldest)
	}
}
