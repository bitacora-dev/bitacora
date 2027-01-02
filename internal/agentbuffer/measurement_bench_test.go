package agentbuffer

import (
	"github.com/bitacora-dev/bitacora/internal/schema"
	"testing"
	"time"
)

const benchHost = "01J8X0000000000000000000"

// fillActiveSegment puts the pending cpu_consumers snapshot and then
// metrics up to just under the rotation size in the active segment, the
// state of an agent whose hub has been unreachable for a while. It writes
// the file in one go: appending item by item fsyncs each one and takes
// minutes, which measures nothing this benchmark is about.
func fillActiveSegment(tb testing.TB, b *Buffer, base time.Time) {
	tb.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	w, err := newSegmentWriter(b.dir)
	if err != nil {
		tb.Fatal(err)
	}
	b.active = w
	snap := cpuConsumersItem(base)
	b.nextSeq++
	snap.Seq = b.nextSeq
	w.items = append(w.items, snap)
	b.pendingMeasurement = map[schema.InventoryKind]uint64{}
	for size := 0; size < b.segmentBytes-64<<10; size += 180 {
		it := metricItem(benchHost, float64(b.nextSeq), base)
		b.nextSeq++
		it.Seq = b.nextSeq
		w.items = append(w.items, it)
	}
	if err := w.rewrite(); err != nil {
		tb.Fatal(err)
	}
	b.totalLen = len(w.items)
	b.pendingMeasurement[snap.Inventory.Kind] = snap.Seq
}

// BenchmarkAppendMeasurementNearFullSegment measures one 30 s
// cpu_consumers Append while the hub is unreachable and the active segment
// is near its maximum size (ADR-0033 review, point 4). Append holds the
// buffer mutex for its whole duration, so ns/op is the time under it.
func BenchmarkAppendMeasurementNearFullSegment(b *testing.B) {
	buf, err := Open(b.TempDir(), WithCapacity(24*time.Hour, 1<<40))
	if err != nil {
		b.Fatal(err)
	}
	defer buf.Close()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	fillActiveSegment(b, buf, base)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := buf.Append(cpuConsumersItem(base.Add(time.Duration(i+1) * 30 * time.Second))); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkAppendMetricNearFullSegment is the baseline: an ordinary
// Append into the same segment, one write and one fsync.
func BenchmarkAppendMetricNearFullSegment(b *testing.B) {
	buf, err := Open(b.TempDir(), WithCapacity(24*time.Hour, 1<<40))
	if err != nil {
		b.Fatal(err)
	}
	defer buf.Close()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	fillActiveSegment(b, buf, base)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := buf.Append(metricItem(benchHost, float64(i), base)); err != nil {
			b.Fatal(err)
		}
	}
}
