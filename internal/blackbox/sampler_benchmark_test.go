package blackbox

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// BenchmarkSamplerStat isolates the CPU and process-count portion of a
// blackbox sample. It does not model collectors, journald or transport.
func BenchmarkSamplerStat(b *testing.B) {
	root := b.TempDir()
	var stat strings.Builder
	stat.WriteString(fmtLine("cpu", 64000, 64000))
	for i := 0; i < 64; i++ {
		stat.WriteString(fmtLine(fmt.Sprintf("cpu%d", i), 1000, 1000))
	}
	stat.WriteString("intr 100 1 2\nctxt 500\nbtime 1719400000\nprocesses 100\nprocs_running 3\nprocs_blocked 1\nsoftirq 100 1 2 3 4 5 6 7 8 9 10\n")
	if err := os.WriteFile(filepath.Join(root, "stat"), []byte(stat.String()), 0o644); err != nil {
		b.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "loadavg"), []byte("0.50 0.40 0.30 1/200 12345\n"), 0o644); err != nil {
		b.Fatal(err)
	}
	s, err := NewSampler(root, root)
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		var sample Sample
		s.sampleCPU(&sample)
		s.sampleLoad(&sample)
		s.prevAt = time.Unix(1, 0)
	}
}
