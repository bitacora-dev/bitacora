// Package systemd discovers the host's systemd timers and services over the
// system D-Bus and publishes them as inventory, plus one Job per finished
// timer-triggered invocation (ADR-0031, ADR-0010).
//
// It is read-only by construction (ADR-0012): the only bus calls it can make
// are ListUnitsByPatterns and Properties.GetAll, behind the Bus interface in
// bus.go, and allowlist_test.go keeps it that way. It runs no command and
// needs no privilege (ADR-0005): the system bus lets any local user read
// unit state.
package systemd

import (
	"context"
	"crypto/sha256"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

const (
	// CursorConfigKey is the collector.Config key that relocates the job
	// cursor (tests, non-standard state directories).
	CursorConfigKey = "systemd_cursor_file"

	// watchCycles is how many cycles a service is re-read after its timer
	// fired, waiting for the new invocation to show up and finish. The
	// timer's LastTriggerUSec moves the instant it elapses, while the
	// service's start is still queued; read at that moment the service shows
	// the previous invocation, and if the run is short it ends before the
	// next cycle with an identical list row (failed → failed). Ten cycles is
	// five minutes, the same bound as the full refresh; a run that lasts
	// longer changes its row when it ends, which is seen anyway.
	watchCycles = 10

	// fullRefreshInterval bounds how stale the Unit interface of a unit
	// whose list row did not change can get (FragmentPath after a
	// daemon-reload, an InvocationID that turned over between two cycles).
	// The heavier Service interface is never re-read just because of it;
	// see refreshService.
	fullRefreshInterval = 5 * time.Minute

	// republishInterval is the longest an unchanged snapshot goes unsent.
	// A changed one is sent the cycle the change is seen. Measured on a host
	// with 221 services (ADR-0024): the service snapshot is ~88 KB of JSON,
	// and resending it every 30 s made it more than half of everything the
	// agent buffers; while the hub is unreachable the buffer holds those
	// items in memory until its segment seals, which took the agent from
	// ~22 MB to ~44 MB RSS. Five minutes is the cadence of the other
	// inventory collectors (shares, users, scheduledjobs), so the hub
	// already treats a snapshot that old as current.
	republishInterval = 5 * time.Minute
)

// Collector implements collector.Collector for systemd units.
type Collector struct {
	hostID     string
	cursorPath string
	dial       func(context.Context) (Bus, error)
	now        func() time.Time

	// cgroupRoot and procRoot are where the recognizers read process
	// membership from (tests point them at a fake tree).
	cgroupRoot  string
	procRoot    string
	recognizers []recognizer

	// mu serialises Collect: the runtime abandons a Collect that outlives
	// its timeout without waiting for it, so the next cycle could otherwise
	// overlap the previous one on the state below.
	mu       sync.Mutex
	bus      Bus
	units    map[string]*unitState
	lastFull time.Time
	cursor   map[string]string

	// published remembers, per kind, what was last handed to the sink and
	// when, so an unchanged snapshot is not resent every cycle.
	published map[schema.InventoryKind]publication
}

// publication is the fingerprint of the last snapshot sent for one kind.
type publication struct {
	digest [sha256.Size]byte
	at     time.Time
}

// unitState is what is remembered about one unit between cycles.
type unitState struct {
	row Unit

	unit       unitProps
	unitLoaded bool

	timer       timerProps
	timerLoaded bool

	service       serviceProps
	serviceLoaded bool

	// watchLeft > 0 while the service is re-read every cycle after its
	// timer fired; watchFrom is the InvocationID it had when the timer
	// fired, so the watch ends once a different invocation has finished.
	watchLeft int
	watchFrom string

	// recognized holds the attributes a recognizer added this cycle;
	// recognizerState is that recognizer's memory of the unit, carried
	// between cycles (see recognizer.go).
	recognized      schema.Labels
	recognizerState any
}

// New returns a collector with production defaults.
func New() *Collector {
	return &Collector{
		cursorPath: DefaultCursorPath,
		dial:       dialSystemBus,
		now:        time.Now,
		cgroupRoot: DefaultCgroupRoot,
		procRoot:   DefaultProcRoot,
	}
}

// Name implements collector.Collector.
func (c *Collector) Name() string { return "systemd" }

// Requires implements collector.Collector. A host without systemd, or
// without a reachable system bus socket, reports the capability as
// unavailable and the runtime never registers this collector; the rest of
// the agent is unaffected.
func (c *Collector) Requires() []collector.Capability {
	return []collector.Capability{capabilities.InitSystemd, capabilities.InitSystemdBus}
}

// Init implements collector.Collector. It does not connect: the bus is
// dialled lazily by Collect, so a bus that is briefly unavailable at agent
// start only delays the first snapshot instead of disabling the collector
// for the life of the process.
func (c *Collector) Init(_ context.Context, cfg collector.Config, host *collector.HostInfo) error {
	if host != nil {
		c.hostID = host.ID
	}
	if v, ok := cfg[CursorConfigKey].(string); ok && v != "" {
		c.cursorPath = v
	}
	if c.cursorPath == "" {
		c.cursorPath = DefaultCursorPath
	}
	if c.dial == nil {
		c.dial = dialSystemBus
	}
	if c.now == nil {
		c.now = time.Now
	}
	if c.cgroupRoot == "" {
		c.cgroupRoot = DefaultCgroupRoot
	}
	if c.procRoot == "" {
		c.procRoot = DefaultProcRoot
	}
	if c.recognizers == nil {
		c.recognizers = []recognizer{runnerRecognizer{cgroupRoot: c.cgroupRoot, procRoot: c.procRoot}}
	}
	c.units = map[string]*unitState{}
	return nil
}

// Close implements collector.Collector.
func (c *Collector) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.dropBus()
}

func (c *Collector) dropBus() error {
	if c.bus == nil {
		return nil
	}
	err := c.bus.Close()
	c.bus = nil
	return err
}

// Collect implements collector.Collector.
//
// One cycle costs one ListUnitsByPatterns call, one GetAll of the small Timer
// interface per timer (LastTriggerUSec moves without the timer's row
// changing, and it is what reveals a run that started and ended between two
// cycles), and the Unit/Service GetAll calls only for units whose row
// changed or whose timer fired. The periodic full refresh re-reads the Unit
// interface of every unit, and the Service interface only of those whose
// InvocationID turned over (ADR-0024: on a host with ~250 units a Service
// GetAll costs about four times a Unit one, ~250 KiB of decoding each).
//
// Nothing is published unless the whole cycle completed: the hub replaces a
// (host, kind) snapshot wholesale, so a partial list would erase units. A
// complete snapshot identical to the last one sent is only resent every
// republishInterval (see publish).
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.units == nil {
		c.units = map[string]*unitState{}
	}
	if c.cursor == nil {
		loaded, err := loadCursor(c.cursorPath)
		if err != nil {
			return err
		}
		c.cursor = loaded
	}
	if c.bus == nil {
		bus, err := c.dial(ctx)
		if err != nil {
			return err
		}
		c.bus = bus
	}

	units, err := c.bus.ListUnits(ctx)
	if err != nil {
		// A broken connection (dbus restarted, socket gone) is not
		// recoverable on the same object: dial again next cycle.
		_ = c.dropBus()
		return err
	}

	now := c.now()
	full := c.lastFull.IsZero() || now.Sub(c.lastFull) >= fullRefreshInterval

	var timers, services []Unit
	for _, u := range units {
		switch {
		case strings.HasSuffix(u.Name, ".timer"):
			timers = append(timers, u)
		case strings.HasSuffix(u.Name, ".service"):
			services = append(services, u)
		}
	}
	sort.Slice(timers, func(i, j int) bool { return timers[i].Name < timers[j].Name })
	sort.Slice(services, func(i, j int) bool { return services[i].Name < services[j].Name })

	// Timers first: a timer that fired marks the service it triggers for a
	// refresh, even if that service's row looks the same as last cycle (a
	// oneshot that ran in between is inactive/dead both times).
	next := make(map[string]*unitState, len(units))
	fired := map[string]bool{}
	for _, u := range timers {
		prev := c.units[u.Name]
		st := c.carry(prev, u)
		if err := c.refreshUnit(ctx, st, prev, full); err != nil {
			return err
		}
		props, err := c.bus.Properties(ctx, u.Path, ifaceTimer)
		if err := contextFailure(ctx, err); err != nil {
			return err
		}
		if err == nil {
			parsed := parseTimerProps(props)
			if prev != nil && prev.timerLoaded && prev.timer.LastTrigger != parsed.LastTrigger {
				fired[parsed.Triggers] = true
			}
			st.timer, st.timerLoaded = parsed, true
		}
		next[u.Name] = st
	}
	for _, u := range services {
		prev := c.units[u.Name]
		st := c.carry(prev, u)
		if err := c.refreshService(ctx, st, prev, full, fired[u.Name]); err != nil {
			return err
		}
		next[u.Name] = st
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	c.recognize(services, next, now)

	c.units = next
	if full {
		c.lastFull = now
	}

	c.publish(sink, schema.InventorySystemdTimer, timerItems(timers, next), now)
	c.publish(sink, schema.InventorySystemdService, serviceItems(services, next), now)

	return c.emitJobs(sink, timers, next)
}

// publish hands one kind's snapshot to the sink when it differs from the last
// one sent, or when the last one is republishInterval old.
func (c *Collector) publish(sink collector.Sink, kind schema.InventoryKind, items []schema.InventoryItem, now time.Time) {
	digest := itemsDigest(items)
	if c.published == nil {
		c.published = map[schema.InventoryKind]publication{}
	}
	if last, ok := c.published[kind]; ok && last.digest == digest && now.Sub(last.at) < republishInterval {
		return
	}
	sink.Inventory(schema.Inventory{
		HostID:     c.hostID,
		Kind:       kind,
		ReportedAt: now.UTC(),
		Schema:     schema.CurrentSchemaVersion,
		Items:      items,
	})
	c.published[kind] = publication{digest: digest, at: now}
}

// itemsDigest fingerprints a snapshot. Items arrive sorted by unit name;
// attributes are hashed in key order so map iteration order is irrelevant.
func itemsDigest(items []schema.InventoryItem) [sha256.Size]byte {
	h := sha256.New()
	keys := make([]string, 0, 16)
	for _, it := range items {
		h.Write([]byte(it.ID))
		h.Write([]byte{0})
		h.Write([]byte(it.Name))
		h.Write([]byte{0})
		keys = keys[:0]
		for k := range it.Attrs {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			h.Write([]byte(k))
			h.Write([]byte{'='})
			h.Write([]byte(it.Attrs[k]))
			h.Write([]byte{0})
		}
		h.Write([]byte{1})
	}
	var out [sha256.Size]byte
	copy(out[:], h.Sum(nil))
	return out
}

// carry starts this cycle's state for a unit from last cycle's.
func (c *Collector) carry(prev *unitState, row Unit) *unitState {
	st := &unitState{row: row}
	if prev != nil {
		st.unit, st.unitLoaded = prev.unit, prev.unitLoaded
		st.timer, st.timerLoaded = prev.timer, prev.timerLoaded
		st.service, st.serviceLoaded = prev.service, prev.serviceLoaded
		st.watchLeft, st.watchFrom = prev.watchLeft, prev.watchFrom
		st.recognizerState = prev.recognizerState
	}
	return st
}

func rowChanged(prev *unitState, row Unit) bool {
	return prev == nil || prev.row != row
}

// refreshUnit re-reads the Unit interface when it is needed. A failed read of
// a single unit (it was unloaded between the list and the read) keeps the
// last known values instead of failing the cycle; only a cancelled or
// expired context aborts.
func (c *Collector) refreshUnit(ctx context.Context, st, prev *unitState, force bool) error {
	if !force && st.unitLoaded && !rowChanged(prev, st.row) {
		return nil
	}
	props, err := c.bus.Properties(ctx, st.row.Path, ifaceUnit)
	if err := contextFailure(ctx, err); err != nil {
		return err
	}
	if err == nil {
		st.unit, st.unitLoaded = parseUnitProps(props), true
	}
	return nil
}

// refreshService re-reads a service. The Service interface's properties
// (Result, ExecMain*, ControlGroup) only move when the unit changes state or
// starts a new invocation, so it is read when the row changed, when the Unit
// read shows a new InvocationID, and on every cycle of the watch that starts
// when its timer fires (a oneshot that ran between two cycles looks
// unchanged in the list) — never just because a full refresh is due.
func (c *Collector) refreshService(ctx context.Context, st, prev *unitState, full, fired bool) error {
	changed := rowChanged(prev, st.row)
	previousInvocation := st.unit.InvocationID
	if fired && st.watchLeft == 0 {
		st.watchLeft, st.watchFrom = watchCycles, previousInvocation
	}
	watching := st.watchLeft > 0
	if err := c.refreshUnit(ctx, st, prev, full || watching || !st.serviceLoaded); err != nil {
		return err
	}
	if st.serviceLoaded && !changed && !watching && st.unit.InvocationID == previousInvocation {
		return nil
	}
	props, err := c.bus.Properties(ctx, st.row.Path, ifaceService)
	if err := contextFailure(ctx, err); err != nil {
		return err
	}
	if err == nil {
		st.service, st.serviceLoaded = parseServiceProps(props), true
	}
	if watching {
		st.watchLeft--
		if st.unit.InvocationID != st.watchFrom && finishedInvocation(st.row, st.unit, st.service) {
			st.watchLeft = 0
		}
	}
	return nil
}

// contextFailure returns the context's error when the cycle was cancelled or
// timed out — whatever err says — and nil otherwise.
func contextFailure(ctx context.Context, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}

// emitJobs turns each timer-triggered service's newly finished invocation
// into one Job. The cursor advances only once the Job reached the durable
// buffer, and it is written to disk before returning; entries for services
// no longer triggered by a seen timer are dropped so the file stays bounded.
func (c *Collector) emitJobs(sink collector.Sink, timers []Unit, states map[string]*unitState) error {
	keep := make(map[string]string, len(c.cursor))
	changed := false
	var firstErr error
	for _, t := range timers {
		ts := states[t.Name]
		if ts == nil || !ts.timerLoaded || !strings.HasSuffix(ts.timer.Triggers, ".service") {
			continue
		}
		svcName := ts.timer.Triggers
		svc := states[svcName]
		if svc == nil || !svc.unitLoaded || !svc.serviceLoaded {
			if last, ok := c.cursor[svcName]; ok {
				keep[svcName] = last
			}
			continue
		}
		last, seen := c.cursor[svcName]
		if seen {
			keep[svcName] = last
		}
		if !finishedInvocation(svc.row, svc.unit, svc.service) || (seen && last == svc.unit.InvocationID) {
			continue
		}
		if _, done := keep[svcName]; done && keep[svcName] == svc.unit.InvocationID {
			continue // two timers triggering the same service
		}
		job := buildJob(c.hostID, svc.row, svc.unit, svc.service, ts.timer)
		if err := appendJob(sink, job); err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		keep[svcName] = svc.unit.InvocationID
		changed = true
	}
	if len(keep) != len(c.cursor) {
		changed = true
	}
	if len(keep) > maxCursorEntries {
		keep = boundCursor(keep)
		changed = true
	}
	if changed {
		if err := saveCursor(c.cursorPath, keep); err != nil {
			// Keep the in-memory cursor anyway: within this process the
			// jobs are not re-emitted; after a restart they would be, with
			// the same IDs, which the hub absorbs.
			c.cursor = keep
			return err
		}
	}
	c.cursor = keep
	return firstErr
}

// appendJob prefers a Sink that reports whether the Job reached the durable
// buffer, like the job spool importer does; a plain Sink is trusted.
func appendJob(sink collector.Sink, job schema.Job) error {
	if a, ok := sink.(interface{ AppendJob(schema.Job) error }); ok {
		return a.AppendJob(job)
	}
	if j, ok := sink.(interface{ Job(schema.Job) }); ok {
		j.Job(job)
	}
	return nil
}

func boundCursor(m map[string]string) map[string]string {
	names := make([]string, 0, len(m))
	for k := range m {
		names = append(names, k)
	}
	sort.Strings(names)
	out := make(map[string]string, maxCursorEntries)
	for _, k := range names[:maxCursorEntries] {
		out[k] = m[k]
	}
	return out
}

func commonAttrs(st *unitState) schema.Labels {
	attrs := schema.Labels{
		"description":  truncate(st.row.Description, maxDescriptionLen),
		"load_state":   truncate(st.row.LoadState, maxStateLen),
		"active_state": truncate(st.row.ActiveState, maxStateLen),
		"sub_state":    truncate(st.row.SubState, maxStateLen),
	}
	// Origin is only stated once the unit's FragmentPath has actually been
	// read; a unit whose properties could not be read yet has no origin
	// rather than a guessed "other".
	if st.unitLoaded {
		attrs["fragment_path"] = st.unit.FragmentPath
		attrs["unit_file_state"] = st.unit.UnitFileState
		attrs["active_since"] = formatUsec(st.unit.InactiveExit)
		attrs["origin"] = unitOrigin(st.unit.FragmentPath)
	}
	return attrs
}

func timerItems(timers []Unit, states map[string]*unitState) []schema.InventoryItem {
	items := make([]schema.InventoryItem, 0, len(timers))
	for _, u := range timers {
		st := states[u.Name]
		attrs := commonAttrs(st)
		attrs["unit"] = st.timer.Triggers
		attrs["calendar"] = st.timer.Calendar
		attrs["monotonic"] = st.timer.Monotonic
		attrs["last_trigger"] = formatUsec(st.timer.LastTrigger)
		attrs["next_elapse"] = formatUsec(st.timer.NextElapse)
		attrs["persistent"] = formatBool(st.timer.Persistent)
		items = append(items, schema.InventoryItem{ID: u.Name, Name: u.Name, Attrs: dropEmpty(attrs)})
	}
	return items
}

func serviceItems(services []Unit, states map[string]*unitState) []schema.InventoryItem {
	items := make([]schema.InventoryItem, 0, len(services))
	for _, u := range services {
		st := states[u.Name]
		attrs := commonAttrs(st)
		attrs["type"] = st.service.Type
		attrs["result"] = st.service.Result
		attrs["exec_main_start"] = formatUsec(st.service.ExecMainStart)
		attrs["exec_main_exit"] = formatUsec(st.service.ExecMainExit)
		// ExecMainStatus is 0 both for "exited 0" and for "has not exited":
		// only state it once the main process actually ended.
		if st.serviceLoaded && st.service.ExecMainExit != 0 {
			attrs["exec_main_status"] = formatInt(st.service.ExecMainState)
		}
		attrs["invocation_id"] = st.unit.InvocationID
		attrs["control_group"] = st.service.ControlGroup
		for k, v := range st.recognized {
			attrs[k] = v
		}
		items = append(items, schema.InventoryItem{ID: u.Name, Name: u.Name, Attrs: dropEmpty(attrs)})
	}
	return items
}

// dropEmpty removes attributes systemd did not report (or that never
// happened, like the last trigger of a timer that never fired), so "absent"
// is never confused with a value.
func dropEmpty(attrs schema.Labels) schema.Labels {
	for k, v := range attrs {
		if v == "" {
			delete(attrs, k)
		}
	}
	return attrs
}
