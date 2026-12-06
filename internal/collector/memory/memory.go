// Package memory implements the memory usage collector (ADR-0007): total,
// available and swap, read from /proc/meminfo via procfs. Requires no host
// capability — /proc/meminfo is always readable without privilege.
package memory

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/prometheus/procfs"

	"github.com/bitacora-dev/bitacora/internal/collector"
)

// Collector emits memory usage in bytes, plus a used-ratio gauge.
type Collector struct {
	fs       procfs.FS
	arcstats string
}

// New returns a collector that reads the real /proc.
func New() *Collector { return &Collector{} }

// Name implements collector.Collector.
func (c *Collector) Name() string { return "memory" }

// Requires implements collector.Collector. /proc/meminfo needs no capability.
func (c *Collector) Requires() []collector.Capability { return nil }

// Init implements collector.Collector. cfg["procfs_path"] overrides the
// procfs mount point — used by tests to point at testdata instead of the
// real /proc.
func (c *Collector) Init(ctx context.Context, cfg collector.Config, host *collector.HostInfo) error {
	mountPoint := procfs.DefaultMountPoint
	if v, ok := cfg["procfs_path"].(string); ok && v != "" {
		mountPoint = v
	}

	fs, err := procfs.NewFS(mountPoint)
	if err != nil {
		return fmt.Errorf("opening procfs at %s: %w", mountPoint, err)
	}
	c.fs = fs
	c.arcstats = filepath.Join(mountPoint, "spl", "kstat", "zfs", "arcstats")
	return nil
}

// Collect implements collector.Collector.
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	mi, err := c.fs.Meminfo()
	if err != nil {
		return fmt.Errorf("reading /proc/meminfo: %w", err)
	}

	if mi.MemTotal != nil {
		sink.Gauge("bitacora_memory_total_bytes", kbToBytes(*mi.MemTotal), nil)
	}
	if mi.MemAvailable != nil {
		sink.Gauge("bitacora_memory_available_bytes", kbToBytes(*mi.MemAvailable), nil)
	}
	// The cache breakdown is optional detail: Buffers and Cached are the
	// anchor, and SReclaimable and Shmem refine it when the kernel reports
	// them. Without the anchor nothing is emitted rather than a guessed zero.
	if mi.Buffers != nil && mi.Cached != nil {
		sink.Gauge("bitacora_memory_cache_bytes", kbToBytes(cacheKB(mi)), nil)
	}
	if mi.Shmem != nil {
		sink.Gauge("bitacora_memory_shmem_bytes", kbToBytes(*mi.Shmem), nil)
	}
	// ZFS ARC is not part of Cached: it is a separate in-kernel cache that
	// the kernel counts as used. A host without ZFS has no file, which is
	// the normal case and not an error.
	if arc, ok := readARCSize(c.arcstats); ok {
		sink.Gauge("bitacora_memory_zfs_arc_bytes", float64(arc), nil)
	}
	if mi.MemTotal != nil && mi.MemAvailable != nil && *mi.MemTotal > 0 {
		used := float64(*mi.MemTotal - *mi.MemAvailable)
		sink.Gauge("bitacora_memory_used_ratio", used/float64(*mi.MemTotal), nil)
	}
	if mi.SwapTotal != nil {
		sink.Gauge("bitacora_memory_swap_total_bytes", kbToBytes(*mi.SwapTotal), nil)
	}
	if mi.SwapFree != nil {
		sink.Gauge("bitacora_memory_swap_free_bytes", kbToBytes(*mi.SwapFree), nil)
	}

	return nil
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }

func kbToBytes(kb uint64) float64 { return float64(kb) * 1024 }

// cacheKB is the page cache that can be given back under pressure:
// Buffers + (Cached - Shmem) + SReclaimable. Shmem is subtracted because the
// kernel counts tmpfs and shared memory inside Cached, yet those pages cannot
// be dropped. SReclaimable (reclaimable slab, e.g. dentries) is added because
// it is cache the kernel will free. This matches the cache `free` reports,
// minus shared memory. Callers must have checked Buffers and Cached.
func cacheKB(mi procfs.Meminfo) uint64 {
	cached := *mi.Cached
	if mi.Shmem != nil {
		if *mi.Shmem >= cached {
			cached = 0
		} else {
			cached -= *mi.Shmem
		}
	}
	total := *mi.Buffers + cached
	if mi.SReclaimable != nil {
		total += *mi.SReclaimable
	}
	return total
}

// readARCSize returns the ZFS ARC size in bytes from the "size" row of
// arcstats ("name type data"). Any failure is "not available".
func readARCSize(path string) (uint64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) == 3 && fields[0] == "size" {
			v, err := strconv.ParseUint(fields[2], 10, 64)
			return v, err == nil
		}
	}
	return 0, false
}
