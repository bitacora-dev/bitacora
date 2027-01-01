// Package cpuconsumers implements the collector that says who is consuming
// the CPU (ADR-0033): every 30 s it reads /proc/stat and the cgroup v2
// cpu.stat files in one pass, turns the counter deltas into cores, and
// publishes the top consumers as the cpu_consumers measurement inventory.
//
// It only reads files (ADR-0012), needs no privilege (ADR-0005: cgroup v2
// and /proc/stat are readable by the bitacora user) and never looks into
// /proc/<pid>: no command line, environment, executable, working directory
// or PID ever leaves the host (ADR-0033 section 2).
package cpuconsumers

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

const (
	defaultCgroupRoot = "/sys/fs/cgroup"
	defaultProcStat   = "/proc/stat"
	defaultPasswd     = "/etc/passwd"

	// maxCgroups bounds the cpu.stat files read per cycle and the state
	// kept between cycles (ADR-0033 section 3).
	maxCgroups = 512
	// maxStatRead bounds each cpu.stat read (ADR-0033 section 3).
	maxStatRead = 4 << 10
	// maxProcStatRead bounds the cpu lines of /proc/stat (about 4000 CPUs)
	// and maxPasswdRead the passwd file.
	maxProcStatRead = 256 << 10
	maxPasswdRead   = 1 << 20
	// maxIDBytes is the longest id that leaves the host (ADR-0033 section 2).
	maxIDBytes = 255
)

// Collector implements collector.Collector.
type Collector struct {
	cgroupRoot string
	procStat   string
	passwd     string
	hostID     string

	// now is the injected clock (ADR-0007); tests replace it.
	now func() time.Time
	// beforeRead, when set, runs before every cpu.stat read; tests use it
	// to cancel the context mid-walk.
	beforeRead func()

	prev      *pass
	lastReads int

	// Buffers kept across cycles so a cycle allocates little: the
	// collector runs every 30 s for the life of the agent, and garbage is
	// what grows a Go process's RSS (ADR-0024).
	buf     []byte             // one cpu.stat read
	host    []byte             // the cpu lines of /proc/stat
	dirents []byte             // getdents buffer (fs_linux.go)
	names   []string           // one directory listing
	nodes   []node             // the walk
	levels  [2][]node          // the walk's current and next level
	spare   map[string]cpuStat // the cgroup map of two passes ago, reused
	pathBuf []byte             // builds a child path before interning it
	// paths interns cgroup paths across cycles (old, this cycle's): the
	// same ~100 strings would otherwise be rebuilt every 30 s.
	paths, nextPaths map[string]string
	counted          []bool
	deltas           []cpuStat
	rows             []row
	// users caches pw_name by uid until the passwd file's size or mtime
	// changes.
	users      map[string]string
	usersStamp [2]int64
}

// pass is everything one cycle read: the window end, the host counters and
// the cumulative counters of each cgroup read, by path.
type pass struct {
	at      time.Time
	host    hostTimes
	cgroups map[string]cpuStat
}

type hostTimes struct {
	busy, total uint64 // USER_HZ ticks
	online      int
}

type cpuStat struct {
	usage, user, system uint64 // microseconds
}

// New returns a collector reading the real /sys/fs/cgroup and /proc/stat.
func New() *Collector { return &Collector{now: time.Now} }

// Name implements collector.Collector.
func (c *Collector) Name() string { return "cpuconsumers" }

// Requires implements collector.Collector.
func (c *Collector) Requires() []collector.Capability {
	return []collector.Capability{capabilities.CPUConsumers}
}

// Init implements collector.Collector. cfg["cpuconsumers_cgroup_root"],
// cfg["cpuconsumers_proc_stat"] and cfg["cpuconsumers_passwd_file"] override
// the real paths (tests point them at testdata/). The keys carry the
// collector's name because Resolve hands every collector the same flat
// Config, and docker already reads a "cgroup_root" with another meaning. The capability gate already keeps the collector off a cgroup
// v1 or hybrid host; Init refuses one as well, so a misconfigured root
// fails loudly instead of publishing an empty attribution.
func (c *Collector) Init(ctx context.Context, cfg collector.Config, host *collector.HostInfo) error {
	c.cgroupRoot = stringConfig(cfg, "cpuconsumers_cgroup_root", defaultCgroupRoot)
	c.procStat = stringConfig(cfg, "cpuconsumers_proc_stat", defaultProcStat)
	c.passwd = stringConfig(cfg, "cpuconsumers_passwd_file", defaultPasswd)
	if host != nil {
		c.hostID = host.ID
	}
	if c.now == nil {
		c.now = time.Now
	}
	if _, err := os.Stat(filepath.Join(c.cgroupRoot, "cgroup.controllers")); err != nil {
		return fmt.Errorf("cgroup v2 unified hierarchy not mounted at %s", c.cgroupRoot)
	}
	c.buf = make([]byte, maxStatRead)
	c.host = make([]byte, 8<<10)
	c.prev = nil
	return nil
}

func stringConfig(cfg collector.Config, key, fallback string) string {
	if v, ok := cfg[key].(string); ok && v != "" {
		return v
	}
	return fallback
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }

// Collect implements collector.Collector. The first pass only sets the
// baseline; every later one publishes the snapshot of the window since the
// previous pass. A cancelled pass publishes nothing and keeps the old
// baseline, so the next one measures a longer but honest window.
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	started := c.now()
	host, err := c.readHostTimes()
	if err != nil {
		return fmt.Errorf("reading %s: %w", c.procStat, err)
	}
	tree, err := c.walk(ctx)
	if err != nil {
		return err
	}
	// The pass is stamped at the middle of its reads, so both ends of a
	// window sit where /proc/stat and the cpu.stat files were read, not
	// before them, however long the walk took.
	now := started.Add(c.now().Sub(started) / 2)

	cgroups := c.spare
	if cgroups == nil {
		cgroups = make(map[string]cpuStat, len(tree.nodes))
	}
	clear(cgroups)
	c.spare = nil
	for _, n := range tree.nodes {
		if n.read {
			cgroups[n.path] = n.stat
		}
	}
	cur := &pass{at: now, host: host, cgroups: cgroups}
	prev := c.prev
	c.prev = cur
	if prev == nil {
		return nil
	}
	inv, ok := c.snapshot(prev, cur, tree)
	c.spare = prev.cgroups
	if !ok {
		return nil
	}
	sink.Inventory(inv)
	return nil
}

// --- walking the cgroup tree ----------------------------------------------

// node is one cgroup the walk considered.
type node struct {
	path   string // relative to the cgroup root, "/"-separated, as on disk
	depth  int
	parent int // index into tree.nodes, -1 for a child of the root
	// read is true when cpu.stat was read and parsed.
	read bool
	stat cpuStat
	// descended is true when the walk listed this cgroup's children;
	// hasChildren when that listing found at least one.
	descended   bool
	hasChildren bool
	children    []int
}

type tree struct {
	nodes      []node
	truncated  bool
	unreadable bool
}

// walk reads cpu.stat breadth first: every depth-1 cgroup, then their
// children, then the template-instance level, each level in name order
// (ADR-0033 sections 1 and 3). It stops reading at maxCgroups; whatever is
// left stays inside its parent's counter.
func (c *Collector) walk(ctx context.Context) (tree, error) {
	t := tree{nodes: c.nodes[:0]}
	defer func() { c.nodes = t.nodes[:0] }()
	if c.nextPaths == nil {
		c.nextPaths = make(map[string]string)
	}
	clear(c.nextPaths)
	level, next := c.levels[0][:0], c.levels[1][:0]
	defer func() {
		c.levels[0], c.levels[1] = level[:0], next[:0]
		c.paths, c.nextPaths = c.nextPaths, c.paths
	}()
	level, err := c.children(level, "", -1, 1)
	if err != nil {
		return t, fmt.Errorf("listing %s: %w", c.cgroupRoot, err)
	}
	// allocated counts the nodes the walk holds: like the reads, never
	// more than maxCgroups, so a directory with thousands of children
	// costs no more per cycle than the cap (ADR-0033 section 3).
	if len(level) > maxCgroups {
		t.truncated = true
		level = level[:maxCgroups]
	}
	allocated := len(level)
	reads := 0
	for len(level) > 0 {
		next = next[:0]
		for _, n := range level {
			if err := ctx.Err(); err != nil {
				return t, err
			}
			idx := len(t.nodes)
			if n.parent >= 0 {
				t.nodes[n.parent].children = append(t.nodes[n.parent].children, idx)
			}
			if reads >= maxCgroups {
				t.truncated = true
				t.nodes = append(t.nodes, n)
				continue
			}
			if c.beforeRead != nil {
				c.beforeRead()
				if err := ctx.Err(); err != nil {
					return t, err
				}
			}
			reads++
			st, err := c.readCPUStat(n.path)
			switch {
			case err == nil:
				n.read, n.stat = true, st
			case errors.Is(err, fs.ErrNotExist):
				// Vanished between listing and reading (rule 2): its
				// consumption is in the parent's counter.
			default:
				t.unreadable = true
			}
			if n.read && descends(n) {
				before := len(next)
				if next, err = c.children(next, n.path, idx, n.depth+1); err == nil {
					added := len(next) - before
					n.hasChildren = added > 0
					remaining := maxCgroups - allocated
					if added > remaining {
						t.truncated = true
						next = next[:before+remaining]
						added = remaining
					}
					allocated += added
					n.descended = true
				}
			}
			t.nodes = append(t.nodes, n)
		}
		level, next = next, level
	}
	c.lastReads = reads
	return t, nil
}

// descends is the depth rule of ADR-0033 section 1: every depth-1 cgroup
// is listed; at depth 2 only the template slices system.slice/system-*.slice
// are, so each template instance keeps its name; nothing deeper. In
// particular user-<uid>.slice is never entered: user unit names are chosen
// by each user.
func descends(n node) bool {
	switch n.depth {
	case 1:
		return true
	case 2:
		dir, base := path.Split(n.path)
		return dir == "system.slice/" && strings.HasPrefix(base, "system-") && strings.HasSuffix(base, ".slice")
	default:
		return false
	}
}

// children appends the child cgroups of rel to out, in name order, at most
// maxListed of them; walk trims them to the budget left.
func (c *Collector) children(out []node, rel string, parent, depth int) ([]node, error) {
	dir := c.cgroupRoot
	if rel != "" {
		dir += "/" + rel
	}
	var err error
	c.names, err = c.listDirs(dir, c.names[:0])
	if err != nil {
		return out, err
	}
	// listDirs already returns them in name order, at most maxListed.
	for _, name := range c.names {
		c.pathBuf = c.pathBuf[:0]
		if rel != "" {
			c.pathBuf = append(append(c.pathBuf, rel...), '/')
		}
		c.pathBuf = append(c.pathBuf, name...)
		out = append(out, node{path: c.intern(c.pathBuf), depth: depth, parent: parent})
	}
	return out, nil
}

// intern returns the string for b, reusing last cycle's copy when there is
// one. The lookups convert without allocating; only new paths allocate.
func (c *Collector) intern(b []byte) string {
	p, ok := c.paths[string(b)]
	if !ok {
		if p, ok = c.nextPaths[string(b)]; !ok {
			p = string(b)
		}
	}
	c.nextPaths[p] = p
	return p
}

// readCPUStat reads at most maxStatRead bytes of a cgroup's cpu.stat and
// parses the three counters ADR-0033 uses.
func (c *Collector) readCPUStat(rel string) (cpuStat, error) {
	n, err := readInto(c.cgroupRoot+"/"+rel+"/cpu.stat", c.buf)
	if err != nil {
		return cpuStat{}, err
	}
	var st cpuStat
	found := 0
	for rest := c.buf[:n]; len(rest) > 0; {
		var line []byte
		line, rest, _ = bytes.Cut(rest, newline)
		key, value, ok := bytes.Cut(line, space)
		if !ok {
			continue
		}
		var dst *uint64
		switch string(key) {
		case "usage_usec":
			dst = &st.usage
		case "user_usec":
			dst = &st.user
		case "system_usec":
			dst = &st.system
		default:
			continue
		}
		v, ok := parseUint(value)
		if !ok {
			return cpuStat{}, fmt.Errorf("cpu.stat of %s: bad %s", rel, key)
		}
		*dst = v
		found++
	}
	if found < 3 {
		return cpuStat{}, fmt.Errorf("cpu.stat of %s lacks usage_usec, user_usec or system_usec", rel)
	}
	return st, nil
}

var (
	newline = []byte{'\n'}
	space   = []byte{' '}
)

// parseUint parses an unsigned decimal without allocating.
func parseUint(b []byte) (uint64, bool) {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || len(b) > 20 {
		return 0, false
	}
	var v uint64
	for _, ch := range b {
		if ch < '0' || ch > '9' {
			return 0, false
		}
		d := uint64(ch - '0')
		if v > (math.MaxUint64-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

// readHostTimes reads the aggregate cpu line and counts the per-CPU lines
// of /proc/stat, stopping at the first line that is not a cpu line (the
// long intr line is never parsed). Busy time is exactly the cpu collector's
// definition, so the breakdown adds up to the figure the Processor cell
// already shows (ADR-0033 section 4): user + nice + system + irq + softirq
// + steal; idle and iowait are idle; guest and guest_nice are already in
// user and nice.
func (c *Collector) readHostTimes() (hostTimes, error) {
	n, err := readInto(c.procStat, c.host)
	if err != nil {
		return hostTimes{}, err
	}
	data := c.host[:n]
	// The cpu lines must fit; a host with so many CPUs that they do not
	// gets a bigger buffer once, kept for the next cycles.
	if n == len(c.host) && bytes.HasPrefix(data[bytes.LastIndexByte(data, '\n')+1:], []byte("cpu")) && len(c.host) < maxProcStatRead {
		c.host = make([]byte, min(2*len(c.host), maxProcStatRead))
		return c.readHostTimes()
	}
	var h hostTimes
	seenTotal := false
	for rest := data; len(rest) > 0; {
		var line []byte
		var complete bool
		line, rest, complete = bytes.Cut(rest, newline)
		if !complete || !bytes.HasPrefix(line, []byte("cpu")) {
			break
		}
		if len(line) > 3 && line[3] != ' ' {
			h.online++
			continue
		}
		var v [8]uint64
		fields := line[3:]
		for i := range v {
			fields = bytes.TrimLeft(fields, " ")
			end := bytes.IndexByte(fields, ' ')
			if end < 0 {
				end = len(fields)
			}
			num, ok := parseUint(fields[:end])
			if !ok {
				return hostTimes{}, fmt.Errorf("parsing cpu line %q", line)
			}
			v[i], fields = num, fields[end:]
		}
		user, nice, system, idle, iowait, irq, softirq, steal := v[0], v[1], v[2], v[3], v[4], v[5], v[6], v[7]
		h.busy = user + nice + system + irq + softirq + steal
		h.total = h.busy + idle + iowait
		seenTotal = true
	}
	if !seenTotal || h.online == 0 {
		return hostTimes{}, fmt.Errorf("no cpu lines")
	}
	return h, nil
}

// --- arithmetic -------------------------------------------------------------

// row is one candidate item, in thousandths of a core.
type row struct {
	node     *node
	residual bool
	cores    int64
	user     int64
	system   int64
}

// maxWallDrift is how far the published window (wall clock) may differ
// from the one the figures are divided by (monotonic clock) before the
// pass only becomes the new baseline: a step of the system clock between
// two passes, such as NTP correcting an agent that booted a day ahead.
const maxWallDrift = time.Second

// publishableWindow reports whether the window between two passes can be
// published. It must be positive, no longer than
// schema.MeasurementMaxWindow (the hub rejects longer ones, and a pass
// that follows a suspend or a run of failed cycles is better used as a
// fresh baseline), and its wall-clock length must agree with the measured
// one, so window_start and window_end say what the figures cover. A
// rejected window publishes nothing; the current pass is the baseline of
// the next one either way.
func publishableWindow(start, end time.Time) bool {
	measured := end.Sub(start)
	if measured <= 0 || measured > schema.MeasurementMaxWindow {
		return false
	}
	wall := end.Round(0).Sub(start.Round(0))
	return wall > 0 && wall <= schema.MeasurementMaxWindow && (wall-measured).Abs() <= maxWallDrift
}

// snapshot applies ADR-0033 section 4 to two passes. ok is false when the
// window cannot be published (see publishableWindow) or no host ticks
// elapsed.
func (c *Collector) snapshot(prev, cur *pass, t tree) (schema.Inventory, bool) {
	if !publishableWindow(prev.at, cur.at) {
		return schema.Inventory{}, false
	}
	window := cur.at.Sub(prev.at).Seconds()
	dTotal := float64(cur.host.total) - float64(prev.host.total)
	dBusy := float64(cur.host.busy) - float64(prev.host.busy)
	if dTotal <= 0 {
		return schema.Inventory{}, false
	}
	online := cur.host.online
	onlineMilli := int64(online) * 1000
	busyMilli := toMilli(math.Max(dBusy, 0) / dTotal * float64(online))

	toCores := func(usec float64) int64 { return toMilli(usec / 1e6 / window) }
	inconsistent := false

	// counted[i] is set when node i has a baseline and so do all its
	// ancestors: only then is its delta trusted and subtracted from its
	// parent. A child of an uncounted parent is not counted either, or its
	// consumption would appear twice (once in its row, once in the
	// grandparent's residual).
	counted := slices.Grow(c.counted[:0], len(t.nodes))[:len(t.nodes)]
	clear(counted)
	delta := slices.Grow(c.deltas[:0], len(t.nodes))[:len(t.nodes)]
	c.counted, c.deltas = counted, delta
	for i := range t.nodes {
		n := &t.nodes[i]
		if !n.read || (n.parent >= 0 && !counted[n.parent]) {
			continue
		}
		before, ok := prev.cgroups[n.path]
		if !ok || n.stat.usage < before.usage || n.stat.user < before.user || n.stat.system < before.system {
			continue // no baseline, or a counter that went backwards (rules 3 and 4)
		}
		counted[i] = true
		delta[i] = cpuStat{n.stat.usage - before.usage, n.stat.user - before.user, n.stat.system - before.system}
	}

	rows := c.rows[:0]
	defer func() { c.rows = rows[:0] }()
	for i := range t.nodes {
		if !counted[i] {
			continue
		}
		n := &t.nodes[i]
		d := delta[i]
		if !(n.descended && n.hasChildren) {
			rows = append(rows, row{node: n, cores: toCores(float64(d.usage)), user: toCores(float64(d.user)), system: toCores(float64(d.system))})
			continue
		}
		// Rule 1: the parent's own residual, clamped at 0 per cgroup.
		// Children without a baseline, vanished or past the cap are not
		// subtracted, so their consumption stays here (rules 2 and 3).
		res := [3]float64{float64(d.usage), float64(d.user), float64(d.system)}
		for _, ci := range n.children {
			if counted[ci] {
				res[0] -= float64(delta[ci].usage)
				res[1] -= float64(delta[ci].user)
				res[2] -= float64(delta[ci].system)
			}
		}
		if res[0] < 0 && toCores(-res[0])*100 > onlineMilli {
			inconsistent = true
		}
		rows = append(rows, row{
			node: n, residual: true,
			cores: toCores(math.Max(res[0], 0)), user: toCores(math.Max(res[1], 0)), system: toCores(math.Max(res[2], 0)),
		})
	}

	// No consumer can exceed the host within a window measured like this
	// (ADR-0033 section 4); a figure that does is a measurement artefact.
	for i := range rows {
		for _, v := range []*int64{&rows[i].cores, &rows[i].user, &rows[i].system} {
			if *v > onlineMilli {
				*v = onlineMilli
				inconsistent = true
			}
		}
	}

	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].cores != rows[j].cores {
			return rows[i].cores > rows[j].cores
		}
		return rows[i].node.path < rows[j].node.path
	})
	top := rows
	if len(top) > schema.CPUConsumersTopN {
		top = rows[:schema.CPUConsumersTopN]
	}
	var listed, other int64
	for _, r := range top {
		listed += r.cores
	}
	for _, r := range rows[len(top):] {
		other += r.cores
	}
	unattributed := busyMilli - listed - other
	if unattributed < 0 {
		// Rule 5: never publish a negative or spread the error.
		if -unattributed*50 > onlineMilli {
			inconsistent = true
		}
		unattributed = 0
	}

	coverage, reason := schema.CPUCoverageFull, ""
	switch {
	case t.truncated:
		coverage, reason = schema.CPUCoverageTruncated, schema.CPUCoverageReasonCgroupLimit
	case inconsistent:
		coverage, reason = schema.CPUCoveragePartial, schema.CPUCoverageReasonInconsistentWindow
	case t.unreadable:
		coverage, reason = schema.CPUCoveragePartial, schema.CPUCoverageReasonUnreadableCgroup
	}

	header := schema.Labels{
		schema.AttrWindowStart:          prev.at.UTC().Format(time.RFC3339Nano),
		schema.AttrWindowEnd:            cur.at.UTC().Format(time.RFC3339Nano),
		schema.CPUAttrOnlineCPUs:        strconv.Itoa(online),
		schema.CPUAttrHostBusyCores:     formatMilli(busyMilli),
		schema.CPUAttrListedCores:       formatMilli(listed),
		schema.CPUAttrOtherCores:        formatMilli(other),
		schema.CPUAttrUnattributedCores: formatMilli(unattributed),
		schema.CPUAttrSource:            schema.CPUConsumersSource,
		schema.CPUAttrCoverage:          coverage,
	}
	if reason != "" {
		header[schema.CPUAttrCoverageReason] = reason
	}

	names := c.userNames(top)
	items := make([]schema.InventoryItem, 0, len(top))
	for _, r := range top {
		items = append(items, item(r, names))
	}
	return schema.Inventory{
		HostID:     c.hostID,
		Kind:       schema.InventoryCPUConsumers,
		ReportedAt: cur.at,
		Schema:     schema.CurrentSchemaVersion,
		Attrs:      header,
		Items:      items,
	}, true
}

func toMilli(cores float64) int64 { return int64(math.Round(cores * 1000)) }

// formatMilli renders thousandths of a core as a decimal string, so the
// identity host_busy = Σ items + other + unattributed holds digit for digit.
func formatMilli(m int64) string {
	return fmt.Sprintf("%d.%03d", m/1000, m%1000)
}

// --- items -------------------------------------------------------------------

// item builds the inventory item of a row with exactly the closed field
// list of ADR-0033 section 2.
func item(r row, names map[string]string) schema.InventoryItem {
	id := sanitizeID(r.node.path)
	kind, uid, containerID := classify(r.node.path)
	attrs := schema.Labels{
		schema.CPUAttrKind:        string(kind),
		schema.CPUAttrCores:       formatMilli(r.cores),
		schema.CPUAttrUserCores:   formatMilli(r.user),
		schema.CPUAttrSystemCores: formatMilli(r.system),
	}
	if r.residual {
		attrs[schema.CPUAttrResidual] = "true"
	}
	if kind == schema.CPUConsumerUserSlice {
		attrs[schema.CPUAttrUID] = uid
		if name, ok := names[uid]; ok {
			attrs[schema.CPUAttrUserName] = name
		}
	}
	if kind == schema.CPUConsumerContainer {
		attrs[schema.CPUAttrContainerID] = containerID
	}
	return schema.InventoryItem{ID: id, Name: id, Attrs: attrs}
}

// classify maps a cgroup path to its consumer kind (ADR-0033 section 2).
// Names only count as systemd names while every ancestor is a systemd
// slice; anything else (docker/<id> with the cgroupfs driver, a tree some
// other manager created) is a plain cgroup.
func classify(p string) (kind schema.CPUConsumerKind, uid, containerID string) {
	parts := strings.Split(p, "/")
	for _, ancestor := range parts[:len(parts)-1] {
		if !strings.HasSuffix(ancestor, ".slice") {
			return schema.CPUConsumerCgroup, "", ""
		}
	}
	base := parts[len(parts)-1]
	parent := ""
	if len(parts) > 1 {
		parent = parts[len(parts)-2]
	}
	switch {
	case parent == "user.slice" && len(parts) == 2:
		if u, ok := userSliceUID(base); ok {
			return schema.CPUConsumerUserSlice, u, ""
		}
	case parent == "system.slice" && len(parts) == 2:
		if id, ok := dockerScopeID(base); ok {
			return schema.CPUConsumerContainer, "", id
		}
	case parent == "machine.slice" && len(parts) == 2 && strings.HasSuffix(base, ".scope"):
		return schema.CPUConsumerVM, "", ""
	}
	switch {
	case strings.HasSuffix(base, ".slice"):
		return schema.CPUConsumerSystemdSlice, "", ""
	case hasUnitSuffix(base):
		return schema.CPUConsumerSystemdUnit, "", ""
	default:
		return schema.CPUConsumerCgroup, "", ""
	}
}

func hasUnitSuffix(name string) bool {
	for _, suffix := range []string{".service", ".scope", ".socket", ".mount", ".swap"} {
		if strings.HasSuffix(name, suffix) && len(name) > len(suffix) {
			return true
		}
	}
	return false
}

// userSliceUID returns the uid of a user-<uid>.slice name.
func userSliceUID(name string) (string, bool) {
	raw, ok := strings.CutPrefix(name, "user-")
	if !ok {
		return "", false
	}
	raw, ok = strings.CutSuffix(raw, ".slice")
	if !ok || raw == "" {
		return "", false
	}
	if _, err := strconv.ParseUint(raw, 10, 32); err != nil {
		return "", false
	}
	return raw, true
}

// dockerScopeID returns the 12-character id of a docker-<64 hex>.scope
// name, the same truncation ADR-0006 uses for container_id.
func dockerScopeID(name string) (string, bool) {
	raw, ok := strings.CutPrefix(name, "docker-")
	if !ok {
		return "", false
	}
	raw, ok = strings.CutSuffix(raw, ".scope")
	if !ok || len(raw) != 64 {
		return "", false
	}
	for _, r := range raw {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return "", false
		}
	}
	return raw[:12], true
}

// userNames resolves pw_name for the user slices among the published rows,
// from a uid -> name cache rebuilt only when the file's size or mtime changes,
// reading at most maxPasswdRead bytes of the passwd file. Only the name:
// never GECOS, which usually holds a real name, phone or office (ADR-0033
// section 2). An unreadable file or an unknown uid just leaves user_name
// out.
func (c *Collector) userNames(rows []row) map[string]string {
	want := false
	for _, r := range rows {
		if kind, _, _ := classify(r.node.path); kind == schema.CPUConsumerUserSlice {
			want = true
			break
		}
	}
	if !want {
		return nil
	}
	info, err := os.Stat(c.passwd)
	if err != nil {
		return nil
	}
	stamp := [2]int64{info.Size(), info.ModTime().UnixNano()}
	if c.users != nil && stamp == c.usersStamp {
		return c.users
	}
	f, err := os.Open(c.passwd)
	if err != nil {
		return nil
	}
	defer f.Close()
	names := map[string]string{}
	sc := bufio.NewScanner(io.LimitReader(f, maxPasswdRead))
	for sc.Scan() {
		fields := strings.SplitN(sc.Text(), ":", 4)
		if len(fields) < 3 {
			continue
		}
		if _, err := strconv.ParseUint(fields[2], 10, 32); err != nil {
			continue
		}
		if name := sanitizeID(fields[0]); name != "" {
			names[fields[2]] = name
		}
	}
	c.users, c.usersStamp = names, stamp
	return names
}
