// Package hostvitals reports how long the host has been up and its load
// average, read from /proc/uptime and /proc/loadavg (ADR-0007, ADR-0012:
// procfs only, no exec).
package hostvitals

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/bitacora-dev/bitacora/internal/collector"
)

const defaultProcRoot = "/proc"

// Collector is stateless.
type Collector struct {
	procRoot string
}

// New returns a collector with production defaults.
func New() *Collector { return &Collector{} }

// Name implements collector.Collector.
func (c *Collector) Name() string { return "hostvitals" }

// Requires implements collector.Collector. Both files are world-readable.
func (c *Collector) Requires() []collector.Capability { return nil }

// Init implements collector.Collector. cfg["proc_root"] overrides /proc.
func (c *Collector) Init(_ context.Context, cfg collector.Config, _ *collector.HostInfo) error {
	c.procRoot = defaultProcRoot
	if v, ok := cfg["proc_root"].(string); ok && v != "" {
		c.procRoot = v
	}
	return nil
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }

// loadWindows are the /proc/loadavg columns, in order, and the value of the
// `window` label each one is reported under.
var loadWindows = [3]string{"1m", "5m", "15m"}

// Collect implements collector.Collector. Each file degrades on its own: a
// missing or malformed one leaves its metrics out instead of failing the
// cycle, because an error would back off the other file's signal too.
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	if uptime, ok := parseUptime(readFile(filepath.Join(c.procRoot, "uptime"))); ok {
		sink.Gauge("bitacora_host_uptime_seconds", uptime, nil)
	}
	if load, ok := parseLoadavg(readFile(filepath.Join(c.procRoot, "loadavg"))); ok {
		for i, window := range loadWindows {
			sink.Gauge("bitacora_load_average_tasks", load[i], collector.Labels{"window": window})
		}
	}
	return nil
}

func readFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return string(raw)
}

// parseUptime reads the first field of /proc/uptime, "12345.67 54321.00":
// seconds since boot. The second field (idle time, summed over CPUs) is not
// uptime and is ignored.
func parseUptime(content string) (float64, bool) {
	fields := strings.Fields(content)
	if len(fields) < 1 {
		return 0, false
	}
	return parseNonNegative(fields[0])
}

// parseLoadavg reads the first three fields of /proc/loadavg,
// "0.52 0.58 0.59 1/467 12345". All three must be valid: a partial load
// triple is not published.
func parseLoadavg(content string) ([3]float64, bool) {
	fields := strings.Fields(content)
	var load [3]float64
	if len(fields) < 3 {
		return load, false
	}
	for i := range load {
		v, ok := parseNonNegative(fields[i])
		if !ok {
			return [3]float64{}, false
		}
		load[i] = v
	}
	return load, true
}

func parseNonNegative(s string) (float64, bool) {
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < 0 || v != v || v > 1e15 {
		return 0, false
	}
	return v, true
}
