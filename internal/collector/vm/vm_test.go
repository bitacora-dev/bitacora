package vm

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

type counterSample struct {
	name   string
	value  float64
	labels collector.Labels
}

type recordingSink struct {
	counters    []counterSample
	gauges      []counterSample
	inventories []schema.Inventory
}

func (s *recordingSink) Gauge(name string, value float64, labels collector.Labels) {
	s.gauges = append(s.gauges, counterSample{name, value, labels})
}

func (s *recordingSink) Counter(name string, value float64, labels collector.Labels) {
	s.counters = append(s.counters, counterSample{name, value, labels})
}

func (s *recordingSink) Event(collector.Event)                {}
func (s *recordingSink) LogLines(string, []collector.LogLine) {}
func (s *recordingSink) Inventory(inv schema.Inventory)       { s.inventories = append(s.inventories, inv) }

func uuidOf(b byte) [uuidLen]byte {
	var out [uuidLen]byte
	for i := range out {
		out[i] = b + byte(i)
	}
	return out
}

// collectAgainst points a collector at a fake daemon's socket and runs one
// cycle.
func collectAgainst(t *testing.T, socket string) (*recordingSink, error) {
	t.Helper()
	c := New()
	if err := c.Init(context.Background(), collector.Config{"libvirt_socket": socket}, &collector.HostInfo{ID: "host-1"}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	sink := &recordingSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return sink, c.Collect(ctx, sink)
}

func onlyInventory(t *testing.T, sink *recordingSink) schema.Inventory {
	t.Helper()
	if len(sink.inventories) != 1 {
		t.Fatalf("want exactly 1 inventory, got %d", len(sink.inventories))
	}
	return sink.inventories[0]
}

func itemByName(t *testing.T, inv schema.Inventory, name string) schema.InventoryItem {
	t.Helper()
	for _, item := range inv.Items {
		if item.Name == name {
			return item
		}
	}
	t.Fatalf("no inventory item named %q (items: %+v)", name, inv.Items)
	return schema.InventoryItem{}
}

// A running VM and a shut-off one must both appear, each with its state in
// words. This is the task's acceptance criterion: a stopped VM that simply
// vanished from the list would be indistinguishable from one that was
// deleted.
func TestCollectReportsRunningAndShutOffDomains(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{
			name: "builder",
			uuid: uuidOf(0x10),
			id:   3,
			// 4 GiB current, 8 GiB max, expressed in KiB as libvirt does.
			info: domainInfo{State: stateRunning, MaxMem: 8 * 1024 * 1024, Memory: 4 * 1024 * 1024, NrVirtCPU: 4, CPUTime: 12_500_000_000},
		},
		{
			name: "archive",
			uuid: uuidOf(0x40),
			id:   -1,
			info: domainInfo{State: stateShutoff, MaxMem: 2 * 1024 * 1024, Memory: 2 * 1024 * 1024, NrVirtCPU: 2, CPUTime: 0},
		},
	})

	sink, err := collectAgainst(t, daemon.socket)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	inv := onlyInventory(t, sink)
	if inv.Kind != schema.InventoryVM {
		t.Errorf("kind = %q, want %q", inv.Kind, schema.InventoryVM)
	}
	if inv.HostID != "host-1" {
		t.Errorf("host_id = %q, want host-1", inv.HostID)
	}
	if err := inv.Validate(); err != nil {
		t.Errorf("inventory does not validate: %v", err)
	}
	if len(inv.Items) != 2 {
		t.Fatalf("want 2 items, got %d: %+v", len(inv.Items), inv.Items)
	}

	running := itemByName(t, inv, "builder")
	if got := running.Attrs["state"]; got != "running" {
		t.Errorf("builder state = %q, want running", got)
	}
	if got := running.Attrs["running"]; got != "true" {
		t.Errorf("builder running = %q, want true", got)
	}
	if got := running.Attrs["vcpu_count"]; got != "4" {
		t.Errorf("builder vcpu_count = %q, want 4", got)
	}
	// KiB on the wire, bytes in the snapshot (ADR-0006).
	if got := running.Attrs["memory_bytes"]; got != "4294967296" {
		t.Errorf("builder memory_bytes = %q, want 4294967296", got)
	}
	if got := running.Attrs["max_memory_bytes"]; got != "8589934592" {
		t.Errorf("builder max_memory_bytes = %q, want 8589934592", got)
	}
	if got := running.Attrs["libvirt_id"]; got != "3" {
		t.Errorf("builder libvirt_id = %q, want 3", got)
	}
	// The UUID is the item identity, canonically formatted.
	if want := formatUUID(uuidOf(0x10)); running.ID != want {
		t.Errorf("builder id = %q, want %q", running.ID, want)
	}

	stopped := itemByName(t, inv, "archive")
	if got := stopped.Attrs["state"]; got != "shutoff" {
		t.Errorf("archive state = %q, want shutoff", got)
	}
	if got := stopped.Attrs["running"]; got != "false" {
		t.Errorf("archive running = %q, want false", got)
	}
	// An inactive domain's libvirt id is -1, which is not an identifier.
	if _, ok := stopped.Attrs["libvirt_id"]; ok {
		t.Errorf("archive should carry no libvirt_id, got %q", stopped.Attrs["libvirt_id"])
	}
}

// Only a running domain gets a CPU counter. A shut-off domain reports
// cpuTime 0, and emitting that would draw it as running and idle.
func TestCollectEmitsCPUCounterOnlyForRunningDomains(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{name: "builder", uuid: uuidOf(0x10), id: 3, info: domainInfo{State: stateRunning, NrVirtCPU: 4, CPUTime: 12_500_000_000}},
		{name: "archive", uuid: uuidOf(0x40), id: -1, info: domainInfo{State: stateShutoff, NrVirtCPU: 2}},
		{name: "frozen", uuid: uuidOf(0x70), id: 9, info: domainInfo{State: statePaused, NrVirtCPU: 1, CPUTime: 900_000_000}},
	})

	sink, err := collectAgainst(t, daemon.socket)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}

	if len(sink.counters) != 1 {
		t.Fatalf("want exactly 1 counter, got %d: %+v", len(sink.counters), sink.counters)
	}
	sample := sink.counters[0]
	if sample.name != cpuSecondsMetric {
		t.Errorf("counter name = %q, want %q", sample.name, cpuSecondsMetric)
	}
	// Nanoseconds on the wire, seconds in the metric.
	if sample.value != 12.5 {
		t.Errorf("counter value = %v, want 12.5", sample.value)
	}
	if sample.labels["vm_name"] != "builder" {
		t.Errorf("vm_name = %q, want builder", sample.labels["vm_name"])
	}
	if want := formatUUID(uuidOf(0x10)); sample.labels["vm_uuid"] != want {
		t.Errorf("vm_uuid = %q, want %q", sample.labels["vm_uuid"], want)
	}
	if len(sink.gauges) != 0 {
		t.Errorf("this collector emits no gauges, got %+v", sink.gauges)
	}
}

// A paused domain is reported as paused, not folded into stopped: ADR-0015
// names the three states explicitly, and the dashboard has to tell an
// operator which one a VM is in.
func TestCollectReportsEveryLibvirtState(t *testing.T) {
	cases := []struct {
		state uint32
		name  string
		up    string
	}{
		{stateNoState, "nostate", "false"},
		{stateRunning, "running", "true"},
		{stateBlocked, "blocked", "true"},
		{statePaused, "paused", "false"},
		{stateShutdown, "shutdown", "false"},
		{stateShutoff, "shutoff", "false"},
		{stateCrashed, "crashed", "false"},
		{statePMSuspended, "pmsuspended", "false"},
		// A state libvirt adds after this agent was built must stay
		// distinguishable from a known one.
		{99, "unknown_99", "false"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			daemon := newFakeDaemon(t, []fakeDomain{
				{name: "vm", uuid: uuidOf(0x10), id: 1, info: domainInfo{State: tc.state, NrVirtCPU: 1}},
			})
			sink, err := collectAgainst(t, daemon.socket)
			if err != nil {
				t.Fatalf("Collect: %v", err)
			}
			item := itemByName(t, onlyInventory(t, sink), "vm")
			if got := item.Attrs["state"]; got != tc.name {
				t.Errorf("state = %q, want %q", got, tc.name)
			}
			if got := item.Attrs["running"]; got != tc.up {
				t.Errorf("running = %q, want %q", got, tc.up)
			}
		})
	}
}

// No socket at all is the ordinary case on a host where libvirt was removed
// between capability detection and this cycle: not a fault, so it yields an
// empty snapshot and no error. Unlike every other read failure, this one
// really does mean "no VMs here".
func TestCollectWithoutSocketYieldsEmptySnapshot(t *testing.T) {
	sink, err := collectAgainst(t, absentSocket(t))
	if err != nil {
		t.Fatalf("Collect must degrade, got error: %v", err)
	}
	inv := onlyInventory(t, sink)
	if len(inv.Items) != 0 {
		t.Errorf("want no items, got %+v", inv.Items)
	}
	if err := inv.Validate(); err != nil {
		t.Errorf("empty snapshot must still validate: %v", err)
	}
	if len(sink.counters) != 0 {
		t.Errorf("want no counters, got %+v", sink.counters)
	}
}

// A daemon that refuses CONNECT_OPEN — polkit or SASL configured on the
// read-only socket — is a fault on a host where libvirt is present. It must
// return an error and publish nothing: an empty snapshot would wipe the
// stored VM list at the hub.
func TestCollectWithRefusedOpenFailsWithoutPublishing(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{name: "builder", uuid: uuidOf(0x10), id: 3, info: domainInfo{State: stateRunning, NrVirtCPU: 4}},
	})
	daemon.openErr = &errRemote{code: 45, domain: 7, message: "authentication required"}

	sink, err := collectAgainst(t, daemon.socket)
	if err == nil {
		t.Fatal("Collect must return the error, got nil")
	}
	var remote *errRemote
	if !errors.As(err, &remote) || remote.code != 45 {
		t.Errorf("error = %v, want the daemon's libvirt error 45", err)
	}
	assertNothingPublished(t, sink)
}

// A socket file that exists with nobody listening (libvirtd restarting,
// crashed) is present-but-failing: error, no snapshot.
func TestCollectWithRefusedDialFailsWithoutPublishing(t *testing.T) {
	dir, err := os.MkdirTemp("", "bitacora-vm")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "sock-ro")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	// Leave the socket file behind after closing, as a dead daemon does.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = ln.Close()

	sink, err := collectAgainst(t, socket)
	if err == nil {
		t.Fatal("Collect must return the dial error, got nil")
	}
	if errors.Is(err, errNotPresent) {
		t.Errorf("a refused dial is not 'libvirt absent': %v", err)
	}
	assertNothingPublished(t, sink)
}

// absentSocket returns a path in a short temp dir (a UNIX socket path is
// bounded, and t.TempDir() can overflow it) where no socket exists.
func absentSocket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "bitacora-vm")
	if err != nil {
		t.Fatalf("temp dir: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "absent-sock")
}

func assertNothingPublished(t *testing.T, sink *recordingSink) {
	t.Helper()
	if len(sink.inventories) != 0 {
		t.Errorf("a failed read must publish no inventory, got %+v", sink.inventories)
	}
	if len(sink.counters) != 0 {
		t.Errorf("a failed read must publish no counters, got %+v", sink.counters)
	}
}

// One domain destroyed between the list and the info call must not hide the
// others — the routine race on a host where VMs come and go.
func TestCollectSkipsDomainThatDisappeared(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{name: "gone", uuid: uuidOf(0x10), id: 3, infoErr: &errRemote{code: 42, message: "Domain not found"}},
		{name: "builder", uuid: uuidOf(0x40), id: 4, info: domainInfo{State: stateRunning, NrVirtCPU: 2, CPUTime: 1_000_000_000}},
	})

	sink, err := collectAgainst(t, daemon.socket)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	inv := onlyInventory(t, sink)
	if len(inv.Items) != 1 {
		t.Fatalf("want 1 item, got %d: %+v", len(inv.Items), inv.Items)
	}
	if inv.Items[0].Name != "builder" {
		t.Errorf("surviving item = %q, want builder", inv.Items[0].Name)
	}
}

// A malformed reply must become an error — and so no snapshot out of
// Collect — never a panic in an agent that is supposed to run forever.
func TestCollectWithTruncatedReplyFailsWithoutPublishing(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{name: "builder", uuid: uuidOf(0x10), id: 3, info: domainInfo{State: stateRunning, NrVirtCPU: 4}},
		{name: "archive", uuid: uuidOf(0x40), id: -1, info: domainInfo{State: stateShutoff, NrVirtCPU: 2}},
	})
	daemon.corruptListReply = true

	sink, err := collectAgainst(t, daemon.socket)
	if err == nil {
		t.Fatal("Collect must return the decode error, got nil")
	}
	assertNothingPublished(t, sink)
}

// A reply carrying someone else's serial is rejected rather than accepted
// as this call's answer. Accepting it would attribute one domain's numbers
// to another.
func TestCollectRejectsMismatchedSerial(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{name: "builder", uuid: uuidOf(0x10), id: 3, info: domainInfo{State: stateRunning, NrVirtCPU: 4}},
	})
	daemon.mismatchSerial = true

	sink, err := collectAgainst(t, daemon.socket)
	if err == nil {
		t.Fatal("Collect must reject the mismatched reply, got nil error")
	}
	assertNothingPublished(t, sink)
}

// A per-domain failure other than "no such domain" leaves that VM's state
// unknown. Publishing the rest would delete a healthy VM from the panel, so
// the cycle fails instead.
func TestCollectFailsWhenADomainInfoFailsForAnotherReason(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{name: "builder", uuid: uuidOf(0x10), id: 3, info: domainInfo{State: stateRunning, NrVirtCPU: 4}},
		{name: "broken", uuid: uuidOf(0x40), id: 4, infoErr: &errRemote{code: 1, message: "internal error"}},
	})

	sink, err := collectAgainst(t, daemon.socket)
	if err == nil {
		t.Fatal("Collect must fail, got nil")
	}
	assertNothingPublished(t, sink)
}

// The socket deadline expiring part-way down the domain list is the real
// failure that the old code turned into a truncated snapshot: the first
// domain was read, the second never answered.
func TestCollectDeadlineMidListFailsWithoutPublishing(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{name: "alpha", uuid: uuidOf(0x10), id: 1, info: domainInfo{State: stateRunning, NrVirtCPU: 1}},
		{name: "beta", uuid: uuidOf(0x40), id: 2, info: domainInfo{State: stateRunning, NrVirtCPU: 1}},
		{name: "gamma", uuid: uuidOf(0x70), id: 3, info: domainInfo{State: stateRunning, NrVirtCPU: 1}},
	})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) }) // runs before the daemon's stop
	daemon.beforeDomainInfo = func(answered int) {
		if answered >= 2 {
			<-release // never answer the second info call
		}
	}

	c := New()
	if err := c.Init(context.Background(), collector.Config{"libvirt_socket": daemon.socket}, &collector.HostInfo{ID: "host-1"}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	c.timeout = 300 * time.Millisecond // the socket deadline, well inside the cycle context

	sink := &recordingSink{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := c.Collect(ctx, sink)
	if err == nil {
		t.Fatal("Collect must fail on the socket deadline, got nil")
	}
	if ctx.Err() != nil {
		t.Fatalf("the cycle context must still be live (this tests the socket deadline): %v", ctx.Err())
	}
	assertNothingPublished(t, sink)
}

// A modular-only host has no libvirt-sock-ro; the collector falls through to
// virtqemud-sock-ro. A missing socket is skipped, but only a missing one.
func TestCollectFallsBackToModularSocket(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{name: "builder", uuid: uuidOf(0x10), id: 3, info: domainInfo{State: stateRunning, NrVirtCPU: 4}},
	})
	c := New()
	if err := c.Init(context.Background(), nil, &collector.HostInfo{ID: "host-1"}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if len(c.sockets) != 2 || c.sockets[0] != defaultSocket || c.sockets[1] != modularSocket {
		t.Fatalf("default sockets = %v, want [%s %s]", c.sockets, defaultSocket, modularSocket)
	}
	// Same order, test paths: the first is absent, the second is live.
	c.sockets = []string{absentSocket(t), daemon.socket}

	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := len(onlyInventory(t, sink).Items); got != 1 {
		t.Errorf("want 1 item from the modular socket, got %d", got)
	}
}

// The collector must never open anything but the read-only socket, and must
// only ever speak the four read procedures (ADR-0012).
func TestCollectOnlySpeaksReadProcedures(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{name: "builder", uuid: uuidOf(0x10), id: 3, info: domainInfo{State: stateRunning, NrVirtCPU: 4}},
	})

	if _, err := collectAgainst(t, daemon.socket); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	allowed := map[int32]bool{
		procConnectOpen:           true,
		procConnectClose:          true,
		procConnectListAllDomains: true,
		procDomainGetInfo:         true,
	}
	calls := daemon.calls()
	if len(calls) == 0 {
		t.Fatal("the collector made no calls at all")
	}
	for _, proc := range calls {
		if !allowed[proc] {
			t.Errorf("collector called procedure %d, which is not one of the four read procedures", proc)
		}
	}
	if calls[0] != procConnectOpen {
		t.Errorf("first call = %d, want CONNECT_OPEN", calls[0])
	}
}

// A cancelled context is honoured before any dialling happens: ADR-0007
// requires Collect to respect cancellation.
func TestCollectRespectsCancelledContext(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), collector.Config{"libvirt_socket": "/nonexistent"}, &collector.HostInfo{ID: "host-1"}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	sink := &recordingSink{}
	if err := c.Collect(ctx, sink); !errors.Is(err, context.Canceled) {
		t.Errorf("Collect error = %v, want context.Canceled", err)
	}
	if len(sink.inventories) != 0 {
		t.Errorf("a cancelled cycle must report nothing, got %+v", sink.inventories)
	}
}

func TestNameAndRequires(t *testing.T) {
	c := New()
	if c.Name() != "vm" {
		t.Errorf("Name = %q, want vm", c.Name())
	}
	requires := c.Requires()
	if len(requires) != 1 || requires[0] != capabilities.VMLibvirt {
		t.Errorf("Requires = %v, want [%v]", requires, capabilities.VMLibvirt)
	}
}

// The default socket is libvirt's read-only one, and an operator override
// is honoured. A collector that silently fell back to the read-write socket
// would break ADR-0012's guarantee at its only real boundary.
func TestInitDefaultsToReadOnlySocket(t *testing.T) {
	c := New()
	if err := c.Init(context.Background(), nil, nil); err != nil {
		t.Fatalf("Init: %v", err)
	}
	for _, socket := range c.sockets {
		if !strings.HasSuffix(socket, "-sock-ro") {
			t.Errorf("default socket %q is not a read-only socket", socket)
		}
	}
	if len(c.sockets) == 0 || c.sockets[0] != "/var/run/libvirt/libvirt-sock-ro" {
		t.Errorf("default sockets = %v, want libvirt-sock-ro first", c.sockets)
	}
	if c.uri != "" {
		t.Errorf("default uri = %q, want empty so the daemon probes its own default", c.uri)
	}

	override := New()
	if err := override.Init(context.Background(), collector.Config{"libvirt_socket": "/run/custom-ro", "libvirt_uri": "qemu:///system"}, nil); err != nil {
		t.Fatalf("Init: %v", err)
	}
	if len(override.sockets) != 1 || override.sockets[0] != "/run/custom-ro" || override.uri != "qemu:///system" {
		t.Errorf("override not honoured: sockets=%v uri=%q", override.sockets, override.uri)
	}
}

// Dialling must use a UNIX socket, not TCP: libvirt's read-only socket has
// no TCP equivalent, and reaching one would mean leaving the host.
func TestProductionDialUsesUnixSocket(t *testing.T) {
	daemon := newFakeDaemon(t, nil)
	c := New()
	conn, err := c.dial(context.Background(), daemon.socket)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if _, ok := conn.(*net.UnixConn); !ok {
		t.Errorf("conn is %T, want *net.UnixConn", conn)
	}
}

// BenchmarkCollect is this collector's own ADR-0024 evidence. The agent's
// RSS test cannot supply it on a host without libvirt: the capability is
// never detected there, so the collector never registers and the process
// measurement reflects the binary carrying this code rather than the code
// running. This measures one full cycle — connect, list, info per domain,
// snapshot — against the fake daemon over a real socket.
func BenchmarkCollect(b *testing.B) {
	domains := make([]fakeDomain, 0, 16)
	for i := range 16 {
		domains = append(domains, fakeDomain{
			name: "vm-" + strconv.Itoa(i),
			uuid: uuidOf(byte(i)),
			id:   int32(i),
			info: domainInfo{State: stateRunning, MaxMem: 8 * 1024 * 1024, Memory: 4 * 1024 * 1024, NrVirtCPU: 4, CPUTime: uint64(i) * 1e9},
		})
	}

	// newFakeDaemon takes *testing.T; a benchmark needs its own listener.
	dir, err := os.MkdirTemp("", "bitacora-vm-bench")
	if err != nil {
		b.Fatalf("temp dir: %v", err)
	}
	b.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "sock-ro")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		b.Fatalf("listen: %v", err)
	}
	b.Cleanup(func() { _ = ln.Close() })

	daemon := &fakeDaemon{socket: socket, ln: ln, domains: domains, closed: make(chan struct{})}
	daemon.wg.Add(1)
	go daemon.serve()
	b.Cleanup(daemon.stop)

	c := New()
	if err := c.Init(context.Background(), collector.Config{"libvirt_socket": socket}, &collector.HostInfo{ID: "host-1"}); err != nil {
		b.Fatalf("Init: %v", err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		sink := &recordingSink{}
		if err := c.Collect(context.Background(), sink); err != nil {
			b.Fatalf("Collect: %v", err)
		}
		if len(sink.inventories[0].Items) != len(domains) {
			b.Fatalf("want %d items, got %d", len(domains), len(sink.inventories[0].Items))
		}
	}
}

// A cycle cut short part-way down the domain list must publish nothing at
// all. This is not the same case as TestCollectRespectsCancelledContext,
// which never reaches libvirt: here the collector has already read some
// domains and holds a snapshot that is true as far as it goes. Shipping it
// would still be wrong — UpsertInventory replaces the stored snapshot for
// (host, kind) wholesale, so a half-read list reaches the panel as a
// deletion of every domain that was not reached, not as a partial reading.
func TestCollectDiscardsPartialSnapshotWhenCancelledMidRead(t *testing.T) {
	daemon := newFakeDaemon(t, []fakeDomain{
		{
			name: "alpha",
			uuid: uuidOf(0x10),
			id:   1,
			info: domainInfo{State: stateRunning, MaxMem: 1024 * 1024, Memory: 1024 * 1024, NrVirtCPU: 1, CPUTime: 1_000_000_000},
		},
		{
			name: "beta",
			uuid: uuidOf(0x40),
			id:   2,
			info: domainInfo{State: stateRunning, MaxMem: 1024 * 1024, Memory: 1024 * 1024, NrVirtCPU: 1, CPUTime: 2_000_000_000},
		},
		{
			name: "gamma",
			uuid: uuidOf(0x70),
			id:   3,
			info: domainInfo{State: stateRunning, MaxMem: 1024 * 1024, Memory: 1024 * 1024, NrVirtCPU: 1, CPUTime: 3_000_000_000},
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Cancel once the first domain's info has been answered, so the
	// collector's per-domain check aborts the loop with one domain in hand.
	daemon.beforeDomainInfo = func(answered int) {
		if answered == 1 {
			cancel()
		}
	}

	c := New()
	if err := c.Init(context.Background(), collector.Config{"libvirt_socket": daemon.socket}, &collector.HostInfo{ID: "host-1"}); err != nil {
		t.Fatalf("Init: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	sink := &recordingSink{}
	if err := c.Collect(ctx, sink); !errors.Is(err, context.Canceled) {
		t.Errorf("Collect error = %v, want context.Canceled", err)
	}
	if len(sink.inventories) != 0 {
		t.Errorf("a cycle cut short must publish no inventory, got %+v", sink.inventories)
	}
	if len(sink.counters) != 0 {
		t.Errorf("a cycle cut short must publish no counters, got %+v", sink.counters)
	}
}
