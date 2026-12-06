// Package diskio reports cumulative per-device disk I/O counters read from
// /proc/diskstats (ADR-0006, ADR-0007, ADR-0012: procfs and sysfs only, no
// exec).
//
// The counters are raw and monotonic, like the network collector's: the hub
// derives the per-second rate from consecutive samples, so a first cycle
// already produces data and a counter reset is simply a lower next value.
package diskio

import (
	"bufio"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/bitacora-dev/bitacora/internal/collector"
)

const (
	defaultProcRoot = "/proc"
	defaultSysRoot  = "/sys"

	// maxDevices bounds the series this collector can add to a host
	// (ADR-0006): two counters per device, so at most 64 series however
	// many block devices a machine exposes.
	maxDevices = 32

	// sectorBytes is the unit /proc/diskstats counts in, always 512
	// regardless of the device's physical sector size.
	sectorBytes = 512
)

// Collector is stateless: every cycle reads the current counters and reports
// them as-is.
type Collector struct {
	procRoot string
	sysRoot  string
}

// New returns a collector with production defaults.
func New() *Collector { return &Collector{} }

// Name implements collector.Collector.
func (c *Collector) Name() string { return "diskio" }

// Requires implements collector.Collector. /proc/diskstats is world-readable.
func (c *Collector) Requires() []collector.Capability { return nil }

// Init implements collector.Collector. cfg["proc_root"] and cfg["sys_root"]
// override the mount points so tests can point at fixtures.
func (c *Collector) Init(_ context.Context, cfg collector.Config, _ *collector.HostInfo) error {
	c.procRoot = configuredPath(cfg, "proc_root", defaultProcRoot)
	c.sysRoot = configuredPath(cfg, "sys_root", defaultSysRoot)
	return nil
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }

// Collect implements collector.Collector. A missing /proc/diskstats (a
// kernel or container without it) reports nothing instead of failing the
// cycle: an error would back the collector off for a signal that simply does
// not exist on this host.
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	stats, err := readDiskstats(filepath.Join(c.procRoot, "diskstats"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}

	names := make([]string, 0, len(stats))
	for name := range stats {
		names = append(names, name)
	}
	for _, name := range selectDevices(names, c.sysRoot) {
		s := stats[name]
		labels := collector.Labels{"device": name}
		sink.Counter("bitacora_disk_read_bytes_total", float64(s.readSectors*sectorBytes), labels)
		sink.Counter("bitacora_disk_written_bytes_total", float64(s.writtenSectors*sectorBytes), labels)
	}
	return nil
}

func configuredPath(cfg collector.Config, key, fallback string) string {
	if v, ok := cfg[key].(string); ok && v != "" {
		return v
	}
	return fallback
}

type deviceStats struct {
	readSectors, writtenSectors uint64
}

// readDiskstats parses /proc/diskstats: "major minor name reads merged
// sectors-read ms writes merged sectors-written ...". Lines that are short or
// not numeric are skipped, not fatal.
func readDiskstats(path string) (map[string]deviceStats, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	stats := map[string]deviceStats{}
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 10 {
			continue
		}
		read, errRead := strconv.ParseUint(fields[5], 10, 64)
		written, errWritten := strconv.ParseUint(fields[9], 10, 64)
		if errRead != nil || errWritten != nil {
			continue
		}
		stats[fields[2]] = deviceStats{readSectors: read, writtenSectors: written}
	}
	return stats, scanner.Err()
}

// selectDevices decides which entries of /proc/diskstats count as this
// host's disk traffic: physical, whole devices only. Counting every entry
// would report the same byte several times, once on the partition, once on
// the whole disk and again on any md/dm/zfs layer stacked above it, and
// would churn series for loop and zram devices that come and go.
//
// Two tiers, like the network collector's interface selection:
//
//  1. sysfs is the authority. /sys/block lists whole devices only (a
//     partition lives under its parent, never at the top level), and a
//     physical device has a "device" link that md, dm, loop, ram, zram and
//     nbd devices do not. So partitions, RAID/LVM/crypt layers and loop
//     devices fall out by construction, including naming schemes that do
//     not exist yet. Optical and floppy drives are dropped by name.
//  2. If sysfs gives no physical device (it is absent, or this is a
//     container whose /sys/block is empty), fall back to names that are
//     whole physical disks: sdX, vdX, xvdX, hdX, nvmeXnY and mmcblkX.
//
// The result is sorted and capped at maxDevices.
func selectDevices(names []string, sysRoot string) []string {
	sort.Strings(names)

	selected := make([]string, 0, len(names))
	for _, name := range names {
		if isPhysicalBlock(sysRoot, name) {
			selected = append(selected, name)
		}
	}
	if len(selected) == 0 {
		for _, name := range names {
			if wholeDiskName.MatchString(name) {
				selected = append(selected, name)
			}
		}
	}
	if len(selected) > maxDevices {
		selected = selected[:maxDevices]
	}
	return selected
}

var wholeDiskName = regexp.MustCompile(`^(sd[a-z]+|vd[a-z]+|xvd[a-z]+|hd[a-z]+|nvme[0-9]+n[0-9]+|mmcblk[0-9]+)$`)

// isPhysicalBlock reports whether name is a top-level block device backed by
// real hardware (or a hypervisor's virtual disk, which is the host's disk as
// far as the guest is concerned).
func isPhysicalBlock(sysRoot, name string) bool {
	if strings.HasPrefix(name, "sr") || strings.HasPrefix(name, "fd") {
		return false
	}
	_, err := os.Stat(filepath.Join(sysRoot, "block", name, "device"))
	return err == nil
}
