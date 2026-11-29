// Package vm implements the libvirt virtual-machine collector (ADR-0015):
// per domain, its name, its state in libvirt's own vocabulary, its declared
// vCPU count and memory allocation, and its cumulative CPU time as a
// counter the hub differentiates into a percentage.
//
// It talks to libvirt over the read-only UNIX socket with a minimal RPC
// client written in this package (rpc.go) — no CGO, no libvirt-dev, no
// `virsh`. See README.md for why that subset is hand-written instead of
// taking a dependency, and for what this collector deliberately does not
// read.
//
// ADR-0012 holds throughout: the read-only socket is the only thing this
// package opens, the only procedures it can speak are the four read calls
// in rpc.go, and nothing it observes is ever turned into an action.
package vm

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

const (
	// defaultSocket is libvirt's read-only socket, the same path
	// capabilities.Detect probes for VMLibvirt. The read-write socket is
	// never opened, and not merely by convention: a client on this socket
	// is forced read-only by the daemon itself.
	defaultSocket = "/var/run/libvirt/libvirt-sock-ro"

	dialTimeout    = 3 * time.Second
	requestTimeout = 5 * time.Second

	// cpuSecondsMetric is the cumulative counter the hub turns into a
	// percentage. Named to match bitacora_container_cpu_seconds_total so
	// both go through the hub's one counter-differentiation path
	// (counterRatePoints) rather than growing a second notion of "rate".
	cpuSecondsMetric = "bitacora_vm_cpu_seconds_total"
)

// virDomainState values from include/libvirt/libvirt-domain.h. Reported as
// libvirt's own words rather than collapsed into a running/stopped boolean:
// "paused" and "crashed" are different facts from "shut off", and an agent
// that flattened them would make the dashboard unable to tell an operator
// which one happened.
const (
	stateNoState     uint32 = 0
	stateRunning     uint32 = 1
	stateBlocked     uint32 = 2
	statePaused      uint32 = 3
	stateShutdown    uint32 = 4
	stateShutoff     uint32 = 5
	stateCrashed     uint32 = 6
	statePMSuspended uint32 = 7
)

// stateNames maps virDomainState to the canonical attr value. The UI
// translates these keys; it never parses them for meaning beyond the
// `running` attr this collector already derived.
var stateNames = map[uint32]string{
	stateNoState:     "nostate",
	stateRunning:     "running",
	stateBlocked:     "blocked",
	statePaused:      "paused",
	stateShutdown:    "shutdown",
	stateShutoff:     "shutoff",
	stateCrashed:     "crashed",
	statePMSuspended: "pmsuspended",
}

// stateName names a state, falling back to the raw code for a state added
// to libvirt after this agent was built. An unknown state must stay
// distinguishable from a known one, so it is never folded into "nostate".
func stateName(state uint32) string {
	if name, ok := stateNames[state]; ok {
		return name
	}
	return fmt.Sprintf("unknown_%d", state)
}

// isRunning reports whether the guest's CPUs are executing. BLOCKED counts:
// libvirt means "running, but waiting on I/O", which is still a VM that is
// up. PAUSED and PMSUSPENDED do not: the domain exists and holds its
// memory, but it is not executing, and counting it in a "N running" total
// would overstate what the host is doing.
func isRunning(state uint32) bool {
	return state == stateRunning || state == stateBlocked
}

// Collector emits an Inventory of kind vm (ADR-0015) plus one cumulative
// CPU-time counter per running domain.
type Collector struct {
	socket string
	uri    string
	hostID string
	dial   func(ctx context.Context, socket string) (net.Conn, error)
}

// New returns a collector with production defaults.
func New() *Collector {
	return &Collector{
		dial: func(ctx context.Context, socket string) (net.Conn, error) {
			d := net.Dialer{Timeout: dialTimeout}
			return d.DialContext(ctx, "unix", socket)
		},
	}
}

// Name implements collector.Collector.
func (c *Collector) Name() string { return "vm" }

// Requires implements collector.Collector.
func (c *Collector) Requires() []collector.Capability {
	return []collector.Capability{capabilities.VMLibvirt}
}

// Init implements collector.Collector.
//
// libvirt_uri stays empty by default on purpose. An empty URI makes the
// daemon probe its own default connection, so a host running something
// other than QEMU is read correctly without this collector guessing a
// hypervisor on the operator's behalf. An operator whose daemon cannot
// probe can still name the URI explicitly.
func (c *Collector) Init(ctx context.Context, cfg collector.Config, host *collector.HostInfo) error {
	c.socket = defaultSocket
	if v, ok := cfg["libvirt_socket"].(string); ok && v != "" {
		c.socket = v
	}
	if v, ok := cfg["libvirt_uri"].(string); ok {
		c.uri = v
	}
	if host != nil {
		c.hostID = host.ID
	}
	return nil
}

// Collect implements collector.Collector.
//
// A libvirt that cannot be reached or refuses the connection yields an
// empty snapshot, not an error — the same degrade-gracefully posture as
// every other ADR-0015 collector. The distinction the dashboard needs is
// between "this host has no VMs" and "this host has no libvirt", and the
// second one is already carried by the capability manifest: without
// VMLibvirt the runtime never registers this collector at all, so an empty
// snapshot reaching the hub means libvirt is present and answered.
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	domains, _ := c.readDomains(ctx)

	// A cancelled or expired cycle publishes nothing. readDomains hands
	// back whatever it had read so far, and that is deliberately not good
	// enough to ship: UpsertInventory replaces the stored snapshot for
	// (host, kind) wholesale, so a snapshot cut short halfway down a host's
	// domain list would not read as "partial" at the hub — it would delete
	// every VM that had not been reached yet from the panel. Keeping the
	// previous full snapshot is the honest outcome, and the runtime already
	// counts the returned error against this collector.
	if err := ctx.Err(); err != nil {
		return err
	}

	items := make([]schema.InventoryItem, 0, len(domains))
	for _, d := range domains {
		items = append(items, d.item())

		// Only a running domain gets a CPU counter. libvirt reports
		// cpuTime 0 for a shut-off domain, and emitting that would draw a
		// stopped VM as one that is running and idle — the same reason the
		// docker collector reports nothing for a container that is gone
		// rather than a zero.
		if !isRunning(d.info.State) {
			continue
		}
		sink.Counter(cpuSecondsMetric, float64(d.info.CPUTime)/1e9, collector.Labels{
			"vm_uuid": d.uuid,
			"vm_name": d.domain.Name,
		})
	}

	sink.Inventory(schema.Inventory{
		HostID:     c.hostID,
		Kind:       schema.InventoryVM,
		ReportedAt: time.Now().UTC(),
		Schema:     schema.CurrentSchemaVersion,
		Items:      items,
	})
	return nil
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }

// observed is one domain together with the info call's result.
type observed struct {
	domain domain
	uuid   string
	info   domainInfo
}

// item renders one domain as an Inventory item. The UUID is the item id:
// it is the only identity libvirt guarantees stable across a rename, and a
// renamed VM must not read as a new one in a snapshot that replaces its
// predecessor wholesale.
func (o observed) item() schema.InventoryItem {
	attrs := schema.Labels{
		"state":             stateName(o.info.State),
		"running":           strconv.FormatBool(isRunning(o.info.State)),
		"vcpu_count":        strconv.FormatUint(uint64(o.info.NrVirtCPU), 10),
		"memory_bytes":      strconv.FormatUint(kibToBytes(o.info.Memory), 10),
		"max_memory_bytes":  strconv.FormatUint(kibToBytes(o.info.MaxMem), 10),
		"cpu_seconds_total": strconv.FormatFloat(float64(o.info.CPUTime)/1e9, 'f', 3, 64),
	}
	// A libvirt domain id is -1 while the domain is inactive. Reporting
	// that as an identifier would be noise, so it is only carried when the
	// domain actually has one.
	if o.domain.ID >= 0 {
		attrs["libvirt_id"] = strconv.FormatInt(int64(o.domain.ID), 10)
	}
	return schema.InventoryItem{ID: o.uuid, Name: o.domain.Name, Attrs: attrs}
}

// readDomains opens one connection, lists every domain and reads each
// one's info.
func (c *Collector) readDomains(ctx context.Context) ([]observed, error) {
	conn, err := c.dial(ctx, c.socket)
	if err != nil {
		return nil, err
	}
	cl := newClient(conn)
	defer cl.Close()

	// One deadline for the whole exchange rather than one per call: the
	// runtime gives this collector a timeout for the cycle, and a
	// per-call budget could add up past it on a host with many domains.
	deadline := time.Now().Add(requestTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	cl.setDeadline(deadline)

	if err := cl.open(c.uri); err != nil {
		return nil, err
	}
	defer cl.closeConnection()

	domains, err := cl.listAllDomains()
	if err != nil {
		return nil, err
	}

	out := make([]observed, 0, len(domains))
	for _, d := range domains {
		select {
		case <-ctx.Done():
			// Stop reading and report why. What was read so far comes back
			// with the error for the caller's benefit, but Collect does not
			// publish it: Inventory replaces the stored snapshot wholesale,
			// so a list cut short would erase the domains it never reached.
			return out, ctx.Err()
		default:
		}
		info, err := cl.domainGetInfo(d)
		if err != nil {
			// One domain failing (it was destroyed between the list and
			// this call, which is routine) must not hide the others.
			continue
		}
		out = append(out, observed{domain: d, uuid: formatUUID(d.UUID), info: info})
	}
	return out, nil
}
