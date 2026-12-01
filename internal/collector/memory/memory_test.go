package memory

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/prometheus/procfs"

	"github.com/bitacora-dev/bitacora/internal/collector"
)

type recordingSink struct {
	gauges map[string]float64
}

func newRecordingSink() *recordingSink { return &recordingSink{gauges: map[string]float64{}} }

func (s *recordingSink) Gauge(name string, value float64, labels collector.Labels) {
	s.gauges[name] = value
}
func (s *recordingSink) Counter(string, float64, collector.Labels) {}
func (s *recordingSink) Event(collector.Event)                     {}
func (s *recordingSink) LogLines(string, []collector.LogLine)      {}
func (s *recordingSink) Inventory(collector.Inventory)             {}

func TestCollector_ReadsFixtureAndEmitsExpectedValues(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"procfs_path": "testdata/procfs"}, nil); err != nil {
		t.Fatalf("unexpected error initializing against the fixture: %v", err)
	}

	sink := newRecordingSink()
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("unexpected error collecting: %v", err)
	}

	// Fixture: MemTotal 16384000 kB, MemAvailable 8192000 kB, SwapTotal
	// 2097148 kB, SwapFree 2097148 kB.
	wantTotal := 16384000.0 * 1024
	if got := sink.gauges["bitacora_memory_total_bytes"]; got != wantTotal {
		t.Fatalf("expected total %v bytes, got %v", wantTotal, got)
	}

	wantAvailable := 8192000.0 * 1024
	if got := sink.gauges["bitacora_memory_available_bytes"]; got != wantAvailable {
		t.Fatalf("expected available %v bytes, got %v", wantAvailable, got)
	}

	wantUsedRatio := (16384000.0 - 8192000.0) / 16384000.0
	if got := sink.gauges["bitacora_memory_used_ratio"]; got != wantUsedRatio {
		t.Fatalf("expected used ratio %v, got %v", wantUsedRatio, got)
	}

	wantSwapTotal := 2097148.0 * 1024
	if got := sink.gauges["bitacora_memory_swap_total_bytes"]; got != wantSwapTotal {
		t.Fatalf("expected swap total %v bytes, got %v", wantSwapTotal, got)
	}

	wantSwapFree := 2097148.0 * 1024
	if got := sink.gauges["bitacora_memory_swap_free_bytes"]; got != wantSwapFree {
		t.Fatalf("expected swap free %v bytes, got %v", wantSwapFree, got)
	}
}

func TestCollector_UsedRatioIsWithinZeroToOne(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"procfs_path": "testdata/procfs"}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	sink := newRecordingSink()
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	ratio := sink.gauges["bitacora_memory_used_ratio"]
	if ratio < 0 || ratio > 1 {
		t.Fatalf("used ratio must be within [0,1] per ADR-0006, got %v", ratio)
	}
}

func TestCollector_RespectsContextCancellation(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"procfs_path": "testdata/procfs"}, nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := c.Collect(ctx, newRecordingSink()); err == nil {
		t.Fatal("expected Collect to return an error for an already-cancelled context")
	}
}

func collectFrom(t *testing.T, root string) map[string]float64 {
	t.Helper()
	c := New()
	if err := c.Init(context.Background(), collector.Config{"procfs_path": root}, nil); err != nil {
		t.Fatalf("init: %v", err)
	}
	sink := newRecordingSink()
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("collect must not fail on optional sources: %v", err)
	}
	return sink.gauges
}

func TestCollector_CacheBreakdown(t *testing.T) {
	const kb = 1024.0
	cases := []struct {
		name string
		root string
		want map[string]float64
		// absent lists metrics that must NOT be emitted: absent is not zero.
		absent []string
	}{
		{
			// Buffers 512000 + (Cached 3072000 - Shmem 128000); no SReclaimable row.
			name: "no SReclaimable and no ZFS",
			root: "testdata/procfs",
			want: map[string]float64{
				"bitacora_memory_cache_bytes": (512000 + 3072000 - 128000) * kb,
				"bitacora_memory_shmem_bytes": 128000 * kb,
			},
			absent: []string{"bitacora_memory_zfs_arc_bytes"},
		},
		{
			// 256000 + (4096000 - 1024000) + 600000 SReclaimable.
			name: "SReclaimable and ZFS ARC",
			root: "testdata/procfs-zfs",
			want: map[string]float64{
				"bitacora_memory_cache_bytes":   (256000 + 4096000 - 1024000 + 600000) * kb,
				"bitacora_memory_shmem_bytes":   1024000 * kb,
				"bitacora_memory_zfs_arc_bytes": 8589934592,
			},
		},
		{
			name:   "meminfo without the breakdown fields",
			root:   "testdata/procfs-bare",
			want:   map[string]float64{"bitacora_memory_available_bytes": 1024000 * kb},
			absent: []string{"bitacora_memory_cache_bytes", "bitacora_memory_shmem_bytes", "bitacora_memory_zfs_arc_bytes"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := collectFrom(t, tc.root)
			for name, want := range tc.want {
				if got[name] != want {
					t.Errorf("%s = %v, want %v", name, got[name], want)
				}
			}
			for _, name := range tc.absent {
				if _, ok := got[name]; ok {
					t.Errorf("%s must be absent, got %v", name, got[name])
				}
			}
		})
	}
}

func TestCacheKB_ShmemLargerThanCachedDoesNotUnderflow(t *testing.T) {
	buffers, cached, shmem := uint64(100), uint64(50), uint64(80)
	mi := procfs.Meminfo{Buffers: &buffers, Cached: &cached, Shmem: &shmem}
	if got := cacheKB(mi); got != 100 {
		t.Fatalf("cacheKB = %d, want 100 (Cached floors at zero)", got)
	}
}

func TestReadARCSize_MalformedIsNotAvailable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "arcstats")
	if err := os.WriteFile(path, []byte("size 4 notanumber\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, ok := readARCSize(path); ok {
		t.Fatal("malformed size must be reported as unavailable")
	}
}
