// Package docker implements the Docker container collector (ADR-0005,
// ADR-0007): resource metrics come straight from cgroup v2, which needs
// no privilege at all (ADR-0005: "no requiere permiso alguno, y además es
// más barato que consultar la API"). Container names come from
// docker-socket-proxy, best-effort — without it, the collector runs in
// ADR-0005's explicit degraded mode: resource metrics yes, names no.
package docker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/oklog/ulid/v2"
)

// DefaultCgroupRoot is where systemd puts container scopes on a
// docker.service-managed host.
const DefaultCgroupRoot = "/sys/fs/cgroup/system.slice"

// Collector emits per-container CPU and memory usage from cgroup v2.
type Collector struct {
	cgroupRoot string
	metadata   *MetadataClient // nil when no docker-socket-proxy is configured
	hostID     string

	// proxyDown is true while the last metadata request failed. It makes the
	// failure visible once per transition (an event when it starts, another
	// when it ends) instead of once per cycle.
	proxyDown bool
}

// New returns a collector reading the real cgroup v2 hierarchy.
func New() *Collector { return &Collector{} }

// Name implements collector.Collector.
func (c *Collector) Name() string { return "docker" }

// Requires implements collector.Collector. Only cgroupv2 is a hard
// requirement — metadata via docker-socket-proxy is best-effort within
// Collect, not a registration gate, per ADR-0005's degraded-mode design.
func (c *Collector) Requires() []collector.Capability {
	return []collector.Capability{capabilities.ContainerCgroupv2}
}

// Init implements collector.Collector. cfg["cgroup_root"] overrides the
// cgroup v2 root (tests point it at testdata/); cfg["docker_socket_proxy_url"],
// if set, enables container-name lookups.
func (c *Collector) Init(ctx context.Context, cfg collector.Config, host *collector.HostInfo) error {
	c.cgroupRoot = DefaultCgroupRoot
	if v, ok := cfg["cgroup_root"].(string); ok && v != "" {
		c.cgroupRoot = v
	}
	if v, ok := cfg["docker_socket_proxy_url"].(string); ok && v != "" {
		c.metadata = NewMetadataClient(v)
	}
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

	ids, err := listContainerScopes(c.cgroupRoot)
	if err != nil {
		return fmt.Errorf("listing container cgroup scopes: %w", err)
	}

	names := c.reportContainers(ctx, sink)

	for _, id := range ids {
		scopeDir := filepath.Join(c.cgroupRoot, "docker-"+id+".scope")
		labels := labelsFor(id, names)

		if usageSeconds, err := readCPUUsageSeconds(scopeDir); err == nil {
			sink.Counter("bitacora_container_cpu_seconds_total", usageSeconds, labels)
		}
		if memBytes, err := readMemoryCurrent(scopeDir); err == nil {
			sink.Gauge("bitacora_container_memory_bytes", float64(memBytes), labels)
		}
	}

	return nil
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }

// reportContainers makes the one metadata call this collector needs and
// uses it twice: it emits the container inventory, and it returns the
// container ID -> name map the cgroup metrics label themselves with.
//
// The two were separate round trips before, which is wasteful against a
// proxy that answers both from the same list.
//
// Degraded mode (ADR-0005) is the whole subtlety here, and it has two
// genuinely different cases:
//
//   - No proxy configured at all. Nothing is emitted for this kind, so
//     the hub has no snapshot and the panel says it was never told. The
//     collector keeps emitting cgroup metrics, as it always has.
//   - A proxy configured but unreachable or erroring. Nothing is emitted
//     either. An Inventory replaces its stored copy in full, so publishing
//     an empty snapshot here would wipe every known state on one failed
//     request; the previous snapshot, with its own reported_at, stays until
//     a request succeeds (the dashboard shows its age). The failure is
//     not returned from Collect: the proxy is an optional enrichment, and
//     an error would put the whole collector, cgroup metrics included, into
//     the runtime's exponential backoff. It is reported as a timeline event
//     on the transition instead.
//
// Either way the panel never gets a state nobody reported.
func (c *Collector) reportContainers(ctx context.Context, sink collector.Sink) map[string]string {
	if c.metadata == nil {
		return nil
	}

	containers, err := c.metadata.Containers(ctx)
	if err != nil {
		c.noteProxy(sink, err)
		return nil
	}
	c.noteProxy(sink, nil)

	names := make(map[string]string, len(containers))
	items := make([]schema.InventoryItem, 0, len(containers))
	for _, container := range containers {
		if container.Name != "" {
			names[container.ID] = container.Name
		}
		items = append(items, inventoryItem(container))
	}

	sink.Inventory(schema.Inventory{
		HostID:     c.hostID,
		Kind:       schema.InventoryDockerContainer,
		ReportedAt: time.Now().UTC(),
		Schema:     schema.CurrentSchemaVersion,
		Items:      items,
	})
	return names
}

// Upper bounds, in characters, for the free-form strings the proxy supplies
// and the hub stores and the dashboard renders. They are far above anything
// Docker produces in practice (a name is at most a few dozen characters, an
// image reference a couple of hundred) and exist so a misbehaving or hostile
// proxy cannot make one inventory row arbitrarily large.
const (
	maxNameLen   = 128
	maxImageLen  = 256
	maxStatusLen = 128
	maxStateLen  = 32
)

// truncate cuts s to at most limit runes, never in the middle of a UTF-8
// sequence.
func truncate(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}

// noteProxy emits one timeline event when the proxy goes from working to
// failing and one when it comes back, so a degraded optional source is
// visible without a line per cycle. A context cancelled by shutdown is not a
// proxy failure and is ignored.
func (c *Collector) noteProxy(sink collector.Sink, err error) {
	if err != nil && errors.Is(err, context.Canceled) {
		return
	}
	failing := err != nil
	if failing == c.proxyDown {
		return
	}
	c.proxyDown = failing

	event := collector.Event{
		ID:     ulid.Make().String(),
		TS:     time.Now().UTC(),
		HostID: c.hostID,
		Source: "agent",
		Type:   "docker.state_source",
		Schema: schema.CurrentSchemaVersion,
	}
	if failing {
		event.Severity = schema.SeverityWarn
		event.Title = "docker-socket-proxy unreachable: container state is not being refreshed"
		event.Attrs = collector.Labels{"collector": "docker", "reason": truncate(err.Error(), 200)}
	} else {
		event.Severity = schema.SeverityInfo
		event.Title = "docker-socket-proxy reachable again: container state is refreshed"
		event.Attrs = collector.Labels{"collector": "docker"}
	}
	sink.Event(event)
}

// inventoryItem turns one container into its inventory entry.
//
// The ID is truncated to 12 characters for the same reason ADR-0006
// forbids a full container ID as a metric label: it is the identifier
// operators and `docker` itself use, and the other 52 characters buy
// nothing. Every attr is omitted when absent rather than written as an
// empty string or a zero — an attr that is not there reads as "not
// reported" downstream, and that distinction is the whole point of this
// change.
func inventoryItem(container Container) schema.InventoryItem {
	short := shortID(container.ID)
	name := truncate(container.Name, maxNameLen)
	if name == "" {
		name = short
	}

	attrs := schema.Labels{}
	if container.State != "" {
		attrs["state"] = truncate(string(container.State), maxStateLen)
	}
	if container.Health != "" {
		attrs["health"] = string(container.Health)
	}
	if container.Image != "" {
		attrs["image"] = truncate(container.Image, maxImageLen)
	}
	if container.Status != "" {
		attrs["status"] = truncate(container.Status, maxStatusLen)
	}
	if !container.StartedAt.IsZero() {
		attrs["started_at"] = container.StartedAt.Format(time.RFC3339)
	}

	return schema.InventoryItem{ID: short, Name: name, Attrs: attrs}
}

// labelsFor builds the container_id/container_name label pair, truncating
// the ID to 12 characters (ADR-0006) and falling back to the truncated ID
// as the name when no metadata is available — schema.Metric.Validate
// requires container_name whenever container_id is present, and "the ID
// itself" is a defensible, technically-valid fallback for degraded mode
// rather than omitting per-container labels entirely.
func labelsFor(fullID string, names map[string]string) collector.Labels {
	short := shortID(fullID)
	name := names[fullID]
	if name == "" {
		name = short
	}
	return collector.Labels{"container_id": short, "container_name": name}
}

// shortID is ADR-0006's 12-character container ID: bounded cardinality as
// a metric label, and the identifier `docker` itself prints.
func shortID(fullID string) string {
	if len(fullID) > 12 {
		return fullID[:12]
	}
	return fullID
}

// listContainerScopes returns the full container IDs found as
// docker-<id>.scope directories under root.
func listContainerScopes(root string) ([]string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil // no containers running, or cgroup not mounted here
		}
		return nil, err
	}

	var ids []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		name := e.Name()
		if strings.HasPrefix(name, "docker-") && strings.HasSuffix(name, ".scope") {
			id := strings.TrimSuffix(strings.TrimPrefix(name, "docker-"), ".scope")
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func readCPUUsageSeconds(scopeDir string) (float64, error) {
	raw, err := os.ReadFile(filepath.Join(scopeDir, "cpu.stat"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "usage_usec" {
			usec, err := strconv.ParseFloat(fields[1], 64)
			if err != nil {
				return 0, fmt.Errorf("parsing usage_usec: %w", err)
			}
			return usec / 1e6, nil
		}
	}
	return 0, fmt.Errorf("usage_usec not found in cpu.stat")
}

func readMemoryCurrent(scopeDir string) (int64, error) {
	raw, err := os.ReadFile(filepath.Join(scopeDir, "memory.current"))
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
}
