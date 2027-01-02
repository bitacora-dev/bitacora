package hubapi

import (
	"context"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// HostCapabilitiesGetter is the read side of the capability object the hub
// keeps from each host's latest manifest (ADR-0004). /v1/summary uses it to
// tell a capability the agent never declared from one it declared
// unavailable (ADR-0033 section 5).
type HostCapabilitiesGetter interface {
	GetHostCapabilities(ctx context.Context, hostID string) ([]byte, bool, error)
}

// cpuConsumersCapability is the manifest key of ADR-0033's capability.
const cpuConsumersCapability = "cpu.consumers"

// cpuConsumersInterval is the collector's cadence (ADR-0007 30 s class). A
// snapshot whose window ended more than three intervals ago is stale
// (ADR-0033 section 5, the same rule ADR-0005 applies to the spool).
const cpuConsumersInterval = 30 * time.Second

// The states of CPUConsumersSummary.State. The first four are the panel
// states of ADR-0033 section 5; current is a snapshot to show as is.
const (
	CPUConsumersNotDeclared = "not_declared"
	CPUConsumersUnavailable = "unavailable"
	CPUConsumersNoData      = "no_data"
	CPUConsumersStale       = "stale"
	CPUConsumersCurrent     = "current"
)

// maxCapabilityReason bounds the reason the agent declared, which is
// untrusted text.
const maxCapabilityReason = 200

// CPUConsumersSummary is the fixed-size cpu_consumers extract of
// GET /v1/summary (ADR-0033, amendment 2 to ADR-0015): the state, and with
// a snapshot at most three consumers plus other_cores and
// unattributed_cores, so host_busy_cores = Σ top.cores + other_cores +
// unattributed_cores. The full list is GET /v1/inventory?kind=cpu_consumers.
//
// Figures are cores, fractions of one logical CPU, never percentages. The
// header fields are present only with a snapshot (states stale and
// current); without one nothing is sent instead of zeros.
type CPUConsumersSummary struct {
	State string `json:"state"`
	// Reason is the agent's own reason, only in state unavailable.
	Reason string `json:"reason,omitempty"`
	// IntervalSeconds is the collector cadence the staleness rule uses.
	IntervalSeconds   int           `json:"interval_seconds"`
	ReportedAt        *time.Time    `json:"reported_at,omitempty"`
	WindowStart       *time.Time    `json:"window_start,omitempty"`
	WindowEnd         *time.Time    `json:"window_end,omitempty"`
	OnlineCPUs        *int          `json:"online_cpus,omitempty"`
	HostBusyCores     *float64      `json:"host_busy_cores,omitempty"`
	OtherCores        *float64      `json:"other_cores,omitempty"`
	UnattributedCores *float64      `json:"unattributed_cores,omitempty"`
	Coverage          string        `json:"coverage,omitempty"`
	CoverageReason    string        `json:"coverage_reason,omitempty"`
	Top               []CPUConsumer `json:"top"`
}

// CPUConsumer is one row of the extract: the item's closed field list
// (ADR-0033 section 2) as typed JSON, plus container_name, which the hub
// joins from the docker_container inventory by the 12-character id.
type CPUConsumer struct {
	ID            string  `json:"id"`
	Kind          string  `json:"kind"`
	Residual      bool    `json:"residual,omitempty"`
	UID           string  `json:"uid,omitempty"`
	UserName      string  `json:"user_name,omitempty"`
	ContainerID   string  `json:"container_id,omitempty"`
	ContainerName string  `json:"container_name,omitempty"`
	Cores         float64 `json:"cores"`
	UserCores     float64 `json:"user_cores"`
	SystemCores   float64 `json:"system_cores"`
}

// cpuConsumersSummary builds the extract for one host as of now.
func (s *Server) cpuConsumersSummary(ctx context.Context, hostID string, now time.Time) (CPUConsumersSummary, error) {
	out := CPUConsumersSummary{IntervalSeconds: int(cpuConsumersInterval / time.Second), Top: []CPUConsumer{}}

	declared, available, reason, err := s.cpuConsumersCapability(ctx, hostID)
	if err != nil {
		return out, err
	}
	if declared && !available {
		out.State, out.Reason = CPUConsumersUnavailable, reason
		return out, nil
	}

	var inv schema.Inventory
	var ok bool
	if s.Inventories != nil {
		inv, ok, err = s.Inventories.GetInventory(ctx, hostID, schema.InventoryCPUConsumers)
		if err != nil {
			return out, err
		}
	}
	end, hasWindow := inv.WindowEnd()
	if !ok || !hasWindow {
		if declared {
			out.State = CPUConsumersNoData
		} else {
			out.State = CPUConsumersNotDeclared
		}
		return out, nil
	}

	out.State = cpuConsumersFreshness(end, now)
	reported := inv.ReportedAt
	out.ReportedAt = &reported
	out.WindowEnd = &end
	if start, err := time.Parse(time.RFC3339Nano, inv.Attrs[schema.AttrWindowStart]); err == nil {
		out.WindowStart = &start
	}
	if n, err := strconv.Atoi(inv.Attrs[schema.CPUAttrOnlineCPUs]); err == nil {
		out.OnlineCPUs = &n
	}
	out.Coverage = inv.Attrs[schema.CPUAttrCoverage]
	out.CoverageReason = inv.Attrs[schema.CPUAttrCoverageReason]

	top := inv.Items
	if len(top) > schema.CPUConsumersSummaryTopN {
		top = top[:schema.CPUConsumersSummaryTopN]
	}
	// The docker_container inventory is only read when a container made
	// the extract: most summaries name none.
	var names map[string]string
	for _, item := range top {
		if item.Attrs[schema.CPUAttrKind] == string(schema.CPUConsumerContainer) {
			names = s.containerNames(ctx, hostID)
			break
		}
	}
	// Rows beyond the extract are folded into other_cores, in thousandths
	// of a core like the agent computed them, so the identity still holds
	// exactly.
	if other, ok := milliCores(inv.Attrs[schema.CPUAttrOtherCores]); ok {
		for _, it := range inv.Items[len(top):] {
			if m, ok := milliCores(it.Attrs[schema.CPUAttrCores]); ok {
				other += m
			}
		}
		out.OtherCores = coresPtr(other)
	}
	if m, ok := milliCores(inv.Attrs[schema.CPUAttrHostBusyCores]); ok {
		out.HostBusyCores = coresPtr(m)
	}
	if m, ok := milliCores(inv.Attrs[schema.CPUAttrUnattributedCores]); ok {
		out.UnattributedCores = coresPtr(m)
	}
	for _, it := range top {
		out.Top = append(out.Top, cpuConsumerRow(it, names))
	}
	return out, nil
}

// cpuConsumersFreshness is current for a snapshot whose window ended at
// most three intervals ago, and stale otherwise, including a window that
// ends after now plus schema.MeasurementClockSkew: a negative age beyond
// the skew is a clock problem, never a current snapshot (ADR-0033 review,
// MUST 1). Ingest already rejects such windows; this covers rows stored
// before that rule and a hub clock stepped back.
func cpuConsumersFreshness(end, now time.Time) string {
	if now.Sub(end) > 3*cpuConsumersInterval || end.After(now.Add(schema.MeasurementClockSkew)) {
		return CPUConsumersStale
	}
	return CPUConsumersCurrent
}

// cpuConsumersCapability reads what the host's latest manifest said about
// cpu.consumers. declared is false for an agent older than ADR-0033, a host
// that never sent a manifest, or a hub without capability storage.
func (s *Server) cpuConsumersCapability(ctx context.Context, hostID string) (declared, available bool, reason string, err error) {
	return s.capabilityStatus(ctx, hostID, cpuConsumersCapability)
}

// capabilityStatus reads one capability from the host's latest manifest
// (ADR-0004). declared is false when the manifest does not list it (an older
// agent), when the host never sent a manifest, or without capability storage.
func (s *Server) capabilityStatus(ctx context.Context, hostID, name string) (declared, available bool, reason string, err error) {
	if s.Capabilities == nil {
		return false, false, "", nil
	}
	raw, ok, err := s.Capabilities.GetHostCapabilities(ctx, hostID)
	if err != nil || !ok {
		return false, false, "", err
	}
	var caps map[string]struct {
		Available bool   `json:"available"`
		Reason    string `json:"reason"`
	}
	if json.Unmarshal(raw, &caps) != nil {
		return false, false, "", nil
	}
	status, ok := caps[name]
	if !ok {
		return false, false, "", nil
	}
	return true, status.Available, sanitizeText(status.Reason, maxCapabilityReason), nil
}

// containerNames maps the 12-character container id to its name, from the
// host's docker_container inventory (ADR-0033 section 1: the hub joins
// them; the agent does not ask the Docker proxy again).
func (s *Server) containerNames(ctx context.Context, hostID string) map[string]string {
	if s.Inventories == nil {
		return nil
	}
	inv, ok, err := s.Inventories.GetInventory(ctx, hostID, schema.InventoryDockerContainer)
	if err != nil || !ok {
		return nil
	}
	names := make(map[string]string, len(inv.Items))
	for _, it := range inv.Items {
		if it.Name != "" {
			names[it.ID] = it.Name
		}
	}
	return names
}

// joinCPUConsumerContainers adds container_name to the container rows of a
// full cpu_consumers snapshot served by GET /v1/inventory. It copies the
// items it changes, never the stored snapshot's maps.
func (s *Server) joinCPUConsumerContainers(ctx context.Context, inv schema.Inventory) schema.Inventory {
	names := s.containerNames(ctx, inv.HostID)
	if len(names) == 0 {
		return inv
	}
	items := make([]schema.InventoryItem, len(inv.Items))
	for i, it := range inv.Items {
		items[i] = it
		name, ok := names[it.Attrs[schema.CPUAttrContainerID]]
		if it.Attrs[schema.CPUAttrKind] != string(schema.CPUConsumerContainer) || !ok {
			continue
		}
		attrs := make(schema.Labels, len(it.Attrs)+1)
		for k, v := range it.Attrs {
			attrs[k] = v
		}
		attrs["container_name"] = name
		items[i].Attrs = attrs
	}
	inv.Items = items
	return inv
}

func cpuConsumerRow(it schema.InventoryItem, names map[string]string) CPUConsumer {
	row := CPUConsumer{
		ID:          it.ID,
		Kind:        it.Attrs[schema.CPUAttrKind],
		Residual:    it.Attrs[schema.CPUAttrResidual] == "true",
		UID:         it.Attrs[schema.CPUAttrUID],
		UserName:    it.Attrs[schema.CPUAttrUserName],
		ContainerID: it.Attrs[schema.CPUAttrContainerID],
	}
	if row.Kind == string(schema.CPUConsumerContainer) {
		row.ContainerName = names[row.ContainerID]
	}
	for dst, key := range map[*float64]string{&row.Cores: schema.CPUAttrCores, &row.UserCores: schema.CPUAttrUserCores, &row.SystemCores: schema.CPUAttrSystemCores} {
		if m, ok := milliCores(it.Attrs[key]); ok {
			*dst = float64(m) / 1000
		}
	}
	return row
}

// milliCores parses the agent's decimal core figures into thousandths.
// NaN, infinities, negatives and figures above schema.CPUConsumersMaxCores
// are dropped, so the float-to-int conversion is always defined. Ingest
// enforces the tighter per-snapshot bound; this one also covers rows
// stored before it did.
func milliCores(raw string) (int64, bool) {
	f, ok := schema.ParseCPUCores(raw, schema.CPUConsumersMaxCores)
	if !ok {
		return 0, false
	}
	return int64(math.Round(f * 1000)), true
}

func coresPtr(m int64) *float64 {
	v := float64(m) / 1000
	return &v
}

// sanitizeText drops control characters and invalid UTF-8 from untrusted
// agent text and cuts it to max bytes on a rune boundary.
func sanitizeText(s string, max int) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if (r == utf8.RuneError && size <= 1) || r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			continue
		}
		if b.Len()+size > max {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}
