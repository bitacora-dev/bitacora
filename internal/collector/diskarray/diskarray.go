// Package diskarray implements the per-disk storage breakdown ADR-0016
// asks for: instead of one global percentage, one Inventory item per real
// mounted filesystem — capacity/used/available via statfs, plus model,
// serial number, temperature and SMART health status when a matching entry
// exists in bitacora-smart's spool (ADR-0005). It also annotates mounted
// mdraid and SnapRAID members with their read-only array topology,
// including whether a SnapRAID member holds parity or data, while
// continuing to report standalone disks without synthetic array
// attributes.
//
// Every attribute is omitted rather than defaulted when its source is
// absent: a disk with no spool entry reports no temperature at all, which
// a reader can present as "unknown" instead of mistaking a zero for a
// cold disk or a healthy one.
package diskarray

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/spool"
)

const (
	defaultMountsFile   = "/proc/mounts"
	defaultSpoolDir     = "/var/lib/bitacora/spool"
	defaultMDStatFile   = "/proc/mdstat"
	defaultSysBlockDir  = "/sys/block"
	defaultZFSKstatDir  = "/proc/spl/kstat/zfs"
	defaultSnapraidConf = "/etc/snapraid.conf"
)

// pseudoFSTypes are never real disks worth reporting.
var pseudoFSTypes = map[string]bool{
	"proc": true, "sysfs": true, "devtmpfs": true, "tmpfs": true,
	"cgroup": true, "cgroup2": true, "overlay": true, "squashfs": true,
	"devpts": true, "mqueue": true, "debugfs": true, "tracefs": true,
	"securityfs": true, "pstore": true, "bpf": true, "autofs": true,
	"binfmt_misc": true, "hugetlbfs": true, "configfs": true,
	"fusectl": true, "nsfs": true, "efivarfs": true, "rpc_pipefs": true,
}

// Collector emits an Inventory of kind disk (ADR-0016).
type Collector struct {
	mountsFile   string
	spoolDir     string
	mdstatFile   string
	sysBlockDir  string
	zfsKstatDir  string
	snapraidConf string
	hostID       string
}

// New returns a collector with production defaults.
func New() *Collector { return &Collector{} }

// Name implements collector.Collector.
func (c *Collector) Name() string { return "diskarray" }

// Requires implements collector.Collector. Every real host has at least
// a root filesystem to report — no capability gate needed.
func (c *Collector) Requires() []collector.Capability { return nil }

// Init implements collector.Collector.
func (c *Collector) Init(ctx context.Context, cfg collector.Config, host *collector.HostInfo) error {
	c.mountsFile = configuredPath(cfg, "mounts_file", defaultMountsFile)
	c.spoolDir = configuredPath(cfg, "spool_dir", defaultSpoolDir)
	c.mdstatFile = configuredPath(cfg, "mdstat_file", defaultMDStatFile)
	c.sysBlockDir = configuredPath(cfg, "sys_block_dir", defaultSysBlockDir)
	c.zfsKstatDir = configuredPath(cfg, "zfs_kstat_dir", defaultZFSKstatDir)
	c.snapraidConf = configuredPath(cfg, "snapraid_conf", defaultSnapraidConf)
	if host != nil {
		c.hostID = host.ID
	}
	return nil
}

// Collect implements collector.Collector.
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	mounts, err := readRealMounts(c.mountsFile)
	if err != nil {
		mounts = nil
	}
	smart := c.readSMARTIdentities()
	arrays := c.readArrayMembership(mounts)

	items := make([]schema.InventoryItem, 0, len(mounts))
	for _, m := range mounts {
		attrs := schema.Labels{"device": m.device, "fstype": m.fsType}

		if usage, ok := statfsUsage(m.mountpoint); ok {
			attrs["capacity_bytes"] = strconv.FormatUint(usage.total, 10)
			attrs["used_bytes"] = strconv.FormatUint(usage.used, 10)
			attrs["available_bytes"] = strconv.FormatUint(usage.available, 10)
			if usage.fsID != "" {
				attrs["fs_id"] = usage.fsID
			}
		}

		if id, ok := smart[baseDeviceName(m.device)]; ok {
			if id.model != "" {
				attrs["model"] = id.model
			}
			if id.serial != "" {
				attrs["serial"] = id.serial
			}
			if id.temperatureC != nil {
				attrs["temperature_celsius"] = strconv.Itoa(*id.temperatureC)
			}
			if id.smartPassed != nil {
				attrs["smart_status"] = map[bool]string{true: "passed", false: "failed"}[*id.smartPassed]
			}
			if id.spinState != "" {
				attrs["spin_state"] = id.spinState
			}
		}
		for key, value := range arrays[m.device] {
			attrs[key] = value
		}

		items = append(items, schema.InventoryItem{ID: m.mountpoint, Name: m.mountpoint, Attrs: attrs})
	}

	sink.Inventory(schema.Inventory{
		HostID:     c.hostID,
		Kind:       schema.InventoryDisk,
		ReportedAt: time.Now().UTC(),
		Schema:     schema.CurrentSchemaVersion,
		Items:      items,
	})
	return nil
}

func (c *Collector) readArrayMembership(mounts []mountEntry) map[string]schema.Labels {
	membership := make(map[string]schema.Labels)
	if data, err := os.ReadFile(c.mdstatFile); err == nil {
		for _, array := range capabilities.ParseMDStat(data) {
			attrs := schema.Labels{
				"array_type":         string(capabilities.StorageMdraid),
				"array_level":        array.Level,
				"array_member_count": strconv.Itoa(array.MemberCount),
				"array_health":       map[bool]string{true: "degraded", false: "healthy"}[array.Degraded],
			}
			for key, value := range readMDStatus(filepath.Join(c.sysBlockDir, array.Name, "md")) {
				attrs[key] = value
			}
			membership["/dev/"+array.Name] = attrs
		}
	}

	for _, mount := range mounts {
		if mount.fsType != "zfs" {
			continue
		}
		pool := strings.SplitN(mount.device, "/", 2)[0]
		state, err := os.ReadFile(filepath.Join(c.zfsKstatDir, pool, "state"))
		if err != nil {
			continue
		}
		// No array_member_count: it is unknown here (needs `zpool status`), and
		// an absent attribute is how that is expressed.
		membership[mount.device] = schema.Labels{
			"array_type": "storage.zfs", "array_level": pool,
			"array_health": zfsHealth(string(state)),
		}
	}

	data, err := os.ReadFile(c.snapraidConf)
	if err != nil {
		return membership
	}
	snapraid := capabilities.ParseSnapraidConfig(data)
	if len(snapraid.Locations) == 0 {
		return membership
	}
	level := strconv.Itoa(snapraid.ParityDisks) + " parity disks"
	for _, mount := range mounts {
		if !snapraidMountsAt(mount.mountpoint, snapraid.Locations) {
			continue
		}
		role := "data"
		if snapraidMountsAt(mount.mountpoint, snapraid.ParityLocations) {
			role = "parity"
		}
		membership[mount.device] = schema.Labels{
			"array_type":         string(capabilities.StorageSnapraid),
			"array_level":        level,
			"array_member_count": strconv.Itoa(len(snapraid.Locations)),
			"array_health":       "unknown",
			"array_role":         role,
		}
	}
	return membership
}

// readMDStatus reads only kernel-exported per-array state. Missing fields are
// omitted: an unavailable counter or progress is never presented as healthy.
func readMDStatus(dir string) schema.Labels {
	fields := map[string]string{
		"sync_action": "parity_action", "sync_completed": "parity_progress",
		"mismatch_cnt": "parity_mismatch_count", "last_sync_action": "parity_last_action",
	}
	attrs := make(schema.Labels)
	for file, key := range fields {
		if value, err := os.ReadFile(filepath.Join(dir, file)); err == nil && strings.TrimSpace(string(value)) != "" {
			attrs[key] = strings.TrimSpace(string(value))
		}
	}
	return attrs
}

func zfsHealth(state string) string {
	switch strings.ToUpper(strings.TrimSpace(state)) {
	case "ONLINE":
		return "healthy"
	// SUSPENDED is a pool that stopped doing I/O after failures: as severe as
	// FAULTED, never "unknown".
	case "DEGRADED", "FAULTED", "OFFLINE", "UNAVAIL", "REMOVED", "SUSPENDED":
		return "degraded"
	default:
		return "unknown"
	}
}

func snapraidMountsAt(mountpoint string, locations []string) bool {
	mountpoint = filepath.Clean(mountpoint)
	for _, location := range locations {
		location = filepath.Clean(location)
		if location == mountpoint || strings.HasPrefix(location, mountpoint+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }

func configuredPath(cfg collector.Config, key, fallback string) string {
	if v, ok := cfg[key].(string); ok && v != "" {
		return v
	}
	return fallback
}

type mountEntry struct {
	device     string
	mountpoint string
	fsType     string
}

// readRealMounts parses /proc/mounts' fixed 6-field-per-line format
// ("device mountpoint fstype options dump pass"), decoding the octal
// \NNN escapes the kernel uses for spaces and other special characters
// in paths, and dropping every pseudo/virtual filesystem.
func readRealMounts(path string) ([]mountEntry, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var entries []mountEntry
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) < 3 {
			continue
		}
		device, mountpoint, fsType := fields[0], unescapeMountField(fields[1]), fields[2]
		if pseudoFSTypes[fsType] || (!strings.HasPrefix(device, "/dev/") && fsType != "zfs") {
			continue
		}
		entries = append(entries, mountEntry{device: device, mountpoint: mountpoint, fsType: fsType})
	}
	return entries, scanner.Err()
}

func unescapeMountField(s string) string {
	replacer := strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\134`, `\`)
	return replacer.Replace(s)
}

type diskUsage struct {
	total, used, available uint64
	// fsID is statfs' f_fsid, hex encoded: the same for every mount of one
	// filesystem (bind mounts included) and different for different ones,
	// which is what lets a reader tell them apart when /proc/mounts names
	// the same generic device (e.g. /dev/root) for both. Empty when the
	// filesystem reports no id (all zero).
	fsID string
}

func statfsUsage(mountpoint string) (diskUsage, bool) {
	var st unix.Statfs_t
	if err := unix.Statfs(mountpoint, &st); err != nil {
		return diskUsage{}, false
	}
	bsize := uint64(st.Bsize)
	total := uint64(st.Blocks) * bsize
	free := uint64(st.Bfree) * bsize
	avail := uint64(st.Bavail) * bsize
	if total < free {
		return diskUsage{}, false
	}
	usage := diskUsage{total: total, used: total - free, available: avail}
	if st.Fsid.Val[0] != 0 || st.Fsid.Val[1] != 0 {
		usage.fsID = fmt.Sprintf("%08x%08x", uint32(st.Fsid.Val[0]), uint32(st.Fsid.Val[1]))
	}
	return usage, true
}

// baseDeviceName strips a trailing partition number so "/dev/sdc1" and
// "/dev/nvme0n1p1" both match the whole-disk name bitacora-smart reports
// SMART data under ("sdc", "nvme0n1") — the name /sys/block enumerates
// and smarthelper.DeviceLister queries.
//
// This only strips a suffix for the two naming schemes that actually have
// a distinct partition suffix: "sdX<N>" (letters, then a trailing
// partition number) and "nvme<N>n<N>p<N>" (a "pN" partition suffix after
// the whole-disk "nvme0n1" part). Every other scheme this project might
// see — "mdN", "dm-N", "loopN" — has its trailing digits as part of the
// whole-disk name itself, not a partition, and must be left untouched:
// naively stripping any trailing digit run would turn "nvme0n1" into
// "nvme0n" and "md0" into "md", neither of which anything is keyed under.
func baseDeviceName(devicePath string) string {
	name := strings.TrimPrefix(devicePath, "/dev/")

	if strings.HasPrefix(name, "nvme") {
		if idx := strings.LastIndex(name, "p"); idx > 0 {
			if _, err := strconv.Atoi(name[idx+1:]); err == nil {
				return name[:idx]
			}
		}
		return name
	}

	if strings.HasPrefix(name, "sd") {
		end := len(name)
		for end > 0 && name[end-1] >= '0' && name[end-1] <= '9' {
			end--
		}
		if end > 2 { // keep at least "sd" + one letter, e.g. "sda"
			return name[:end]
		}
	}

	return name
}

type smartIdentity struct {
	model  string
	serial string
	// Pointers, not values: smartctl omits these fields entirely on
	// devices that do not report them, and 0 °C or "not passed" are both
	// plausible-looking lies to invent for a disk nobody measured.
	temperatureC *int
	smartPassed  *bool
	spinState    string
}

// readSMARTIdentities reads bitacora-smart's spool entry (ADR-0005) and
// extracts model, serial, current temperature and overall SMART health
// from each device's raw smartctl --json output — leniently: only the few
// well-known fields this needs, tolerant of whatever else smartctl's much
// larger real schema contains.
func (c *Collector) readSMARTIdentities() map[string]smartIdentity {
	entries, err := spool.ReadDir(c.spoolDir)
	if err != nil {
		return nil
	}
	entry, ok := entries["smart"]
	if !ok {
		return nil
	}

	var result struct {
		Devices    map[string]json.RawMessage `json:"devices"`
		SpinStates map[string]string          `json:"spin_states"`
	}
	if err := json.Unmarshal(entry.Data, &result); err != nil {
		return nil
	}

	identities := make(map[string]smartIdentity, len(result.Devices))
	for device, raw := range result.Devices {
		var parsed struct {
			ModelName    string `json:"model_name"`
			SerialNumber string `json:"serial_number"`
			Temperature  *struct {
				Current *int `json:"current"`
			} `json:"temperature"`
			SMARTStatus *struct {
				Passed *bool `json:"passed"`
			} `json:"smart_status"`
		}
		if err := json.Unmarshal(raw, &parsed); err != nil {
			continue
		}
		identity := smartIdentity{model: parsed.ModelName, serial: parsed.SerialNumber}
		if state := result.SpinStates[device]; state == "active" || state == "standby" {
			identity.spinState = state
		}
		if parsed.Temperature != nil {
			identity.temperatureC = parsed.Temperature.Current
		}
		if parsed.SMARTStatus != nil {
			identity.smartPassed = parsed.SMARTStatus.Passed
		}
		identities[device] = identity
	}
	return identities
}
