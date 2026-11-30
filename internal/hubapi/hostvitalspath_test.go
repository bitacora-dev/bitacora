package hubapi_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/agentbuffer"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/collector/diskio"
	"github.com/bitacora-dev/bitacora/internal/collector/hostvitals"
	"github.com/bitacora-dev/bitacora/internal/collector/memory"
	"github.com/bitacora-dev/bitacora/internal/hubapi"
	"github.com/bitacora-dev/bitacora/internal/metricstore"
)

// These tests run the real diskio, hostvitals and memory collectors through
// the real runtime, sink, buffer, metric store and summary handler, for the
// same reason networkpath_test.go does: unit tests with a fake sink never
// call schema validation, so a metric name the contract rejects would pass
// them and never reach storage.

type vitalsHarness struct {
	clock  *steppingClock
	buffer *agentbuffer.Buffer
	proc   string
	cycles int
}

func diskstatsFixture(devices map[string][2]uint64) string {
	out := "   7       0 loop0 1 0 2 0 0 0 0 0 0 0 0\n"
	for name, sectors := range devices {
		out += fmt.Sprintf("   8       0 %s 1 0 %d 0 1 0 %d 0 0 0 0\n", name, sectors[0], sectors[1])
	}
	return out
}

func newVitalsHarness(t *testing.T, base time.Time, disks map[string][2]uint64) *vitalsHarness {
	t.Helper()
	dir := t.TempDir()
	proc := filepath.Join(dir, "proc")
	if err := os.MkdirAll(proc, 0o755); err != nil {
		t.Fatal(err)
	}
	h := &vitalsHarness{proc: proc}
	h.writeProc(t, disks, 100)

	buffer, err := agentbuffer.Open(filepath.Join(dir, "spool"))
	if err != nil {
		t.Fatalf("opening buffer: %v", err)
	}
	t.Cleanup(func() { buffer.Close() })
	clock := &steppingClock{now: base, step: time.Millisecond}
	sink := agentbuffer.NewSink("host-a", buffer, agentbuffer.WithClock(clock.Now))

	cfg := collector.Config{"proc_root": proc, "procfs_path": proc, "sys_root": filepath.Join(dir, "no-sysfs")}
	var regs []collector.Registration
	for _, c := range []collector.Collector{diskio.New(), hostvitals.New(), memory.New()} {
		if err := c.Init(context.Background(), cfg, &collector.HostInfo{ID: "host-a"}); err != nil {
			t.Fatalf("init %s: %v", c.Name(), err)
		}
		regs = append(regs, collector.Registration{Collector: c, Interval: 10 * time.Second, Timeout: 5 * time.Second})
	}
	rt := &collector.Runtime{Clock: clock, Sink: sink}
	rt.Start(context.Background(), regs)
	t.Cleanup(rt.Close)

	h.clock, h.buffer = clock, buffer
	return h
}

func (h *vitalsHarness) writeProc(t *testing.T, disks map[string][2]uint64, uptime int) {
	t.Helper()
	files := map[string]string{
		"diskstats": diskstatsFixture(disks),
		"uptime":    fmt.Sprintf("%d.50 10.00\n", uptime),
		"loadavg":   "0.50 1.50 2.50 1/100 1\n",
		"meminfo":   "MemTotal: 1000 kB\nMemAvailable: 600 kB\nBuffers: 10 kB\nCached: 300 kB\nShmem: 50 kB\nSReclaimable: 20 kB\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(h.proc, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// runCycle fires one collection and waits for the buffer to stop growing, so
// the test never races the runtime's goroutines.
func (h *vitalsHarness) runCycle(t *testing.T) {
	t.Helper()
	before := h.buffer.Len()
	h.clock.advance(10 * time.Second)
	deadline := time.Now().Add(5 * time.Second)
	last, stable := -1, 0
	for time.Now().Before(deadline) {
		n := h.buffer.Len()
		if n > before && n == last {
			stable++
			if stable >= 20 {
				h.cycles++
				return
			}
		} else {
			stable = 0
		}
		last = n
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("cycle %d produced no stable output", h.cycles)
}

func (h *vitalsHarness) store(t *testing.T) *metricstore.Store {
	t.Helper()
	store, err := metricstore.Open(t.TempDir(), 24*time.Hour)
	if err != nil {
		t.Fatalf("opening metric store: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	send := func(ctx context.Context, items []agentbuffer.Item) error {
		for _, item := range items {
			if item.Metric != nil {
				if err := store.Append(ctx, *item.Metric); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if err := h.buffer.Backfill(context.Background(), send, agentbuffer.BackfillOptions{}); err != nil {
		t.Fatalf("draining buffer: %v", err)
	}
	return store
}

// near compares a rate with a 1 % tolerance: the stepping clock is shared by
// the three collectors, so consecutive cycles are 10 s apart plus a few
// milliseconds of per-read step.
func near(got, want float64) bool {
	d := got - want
	if d < 0 {
		d = -d
	}
	return d <= want*0.01
}

func TestHostVitalsPath_DiskRatesPerDeviceAndTotal(t *testing.T) {
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Millisecond)
	h := newVitalsHarness(t, base, map[string][2]uint64{"sda": {0, 0}, "sdb": {0, 0}})
	h.runCycle(t)

	// Over 10 s: sda reads 2000 sectors and writes 1000; sdb reads 200 and
	// writes 0 (idle writes are a measurement, not an absence).
	h.writeProc(t, map[string][2]uint64{"sda": {2000, 1000}, "sdb": {200, 0}}, 110)
	h.runCycle(t)

	summary := fetchSummary(t, h.store(t))

	if len(summary.DiskReadBytesPerSecond) != 1 || !near(summary.DiskReadBytesPerSecond[0].Value, (2000+200)*512/10) {
		t.Fatalf("total read rate = %+v, want one point of %d B/s", summary.DiskReadBytesPerSecond, (2000+200)*512/10)
	}
	if len(summary.DiskWrittenBytesPerSecond) != 1 || !near(summary.DiskWrittenBytesPerSecond[0].Value, 1000*512/10) {
		t.Fatalf("total write rate = %+v", summary.DiskWrittenBytesPerSecond)
	}
	if len(summary.DiskIO) != 2 || summary.DiskIO[0].Device != "sda" || summary.DiskIO[1].Device != "sdb" {
		t.Fatalf("expected devices sda, sdb in order, got %+v", summary.DiskIO)
	}
	sdb := summary.DiskIO[1]
	if len(sdb.WrittenBytesPerSecond) != 1 || sdb.WrittenBytesPerSecond[0].Value != 0 {
		t.Fatalf("an idle device reports a 0 B/s point, got %+v", sdb.WrittenBytesPerSecond)
	}
	if got := sdb.ReadBytesPerSecond[0].Value; !near(got, 200*512/10) {
		t.Fatalf("sdb read rate = %v", got)
	}
}

func TestHostVitalsPath_UptimeLoadAndMemoryBreakdownReachTheSummary(t *testing.T) {
	base := time.Now().Add(-10 * time.Minute).Truncate(time.Millisecond)
	h := newVitalsHarness(t, base, map[string][2]uint64{"sda": {0, 0}})
	h.runCycle(t)

	s := fetchSummary(t, h.store(t))
	last := func(name string, points []hubapi.SeriesPoint, want float64) {
		t.Helper()
		if len(points) != 1 || points[0].Value != want {
			t.Errorf("%s = %+v, want one point of %v", name, points, want)
		}
	}
	last("uptime", s.UptimeSeconds, 100.5)
	last("load 1m", s.Load1m, 0.5)
	last("load 5m", s.Load5m, 1.5)
	last("load 15m", s.Load15m, 2.5)
	// Buffers 10 + (Cached 300 - Shmem 50) + SReclaimable 20 = 280 kB.
	last("cache", s.MemoryCacheBytes, 280*1024)
	last("shmem", s.MemoryShmemBytes, 50*1024)
	// No ZFS in the fixture: absent, not zero.
	if s.MemoryZFSARCBytes == nil || len(s.MemoryZFSARCBytes) != 0 {
		t.Errorf("zfs arc must be an empty (not null, not zero) series, got %#v", s.MemoryZFSARCBytes)
	}
}

func TestHostVitalsPath_UnreportedSignalsAreEmptyNotNull(t *testing.T) {
	store, err := metricstore.Open(t.TempDir(), 24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	s := fetchSummary(t, store)
	for name, points := range map[string][]hubapi.SeriesPoint{
		"disk read": s.DiskReadBytesPerSecond, "disk written": s.DiskWrittenBytesPerSecond,
		"uptime": s.UptimeSeconds, "load 1m": s.Load1m, "cache": s.MemoryCacheBytes,
	} {
		if points == nil || len(points) != 0 {
			t.Errorf("%s must be an empty non-nil slice so JSON says [], got %#v", name, points)
		}
	}
	if s.DiskIO == nil || len(s.DiskIO) != 0 {
		t.Errorf("disk_io must be [], got %#v", s.DiskIO)
	}
}
