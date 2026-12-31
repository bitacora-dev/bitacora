package cpuconsumers

import (
	"context"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/collector"
)

// BenchmarkCollectRealHost runs the collector against this machine's own
// /sys/fs/cgroup and /proc/stat: the cost per cycle ADR-0033 section 3 asks
// to keep small (go test -bench RealHost -benchmem).
func BenchmarkCollectRealHost(b *testing.B) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{}, &collector.HostInfo{ID: "01J8X0000000000000000000"}); err != nil {
		b.Skip(err)
	}
	sink := &captureSink{}
	_ = c.Collect(context.Background(), sink)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = c.Collect(context.Background(), sink)
		sink.inventories = sink.inventories[:0]
	}
	b.ReportMetric(float64(c.lastReads), "cgroups")
}
