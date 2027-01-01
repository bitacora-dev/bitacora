// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"fmt"
	"math"
	"strconv"
)

// CPUConsumerKind classifies one cpu_consumers item (ADR-0033 section 2).
// The enum is closed: a new value needs an amendment to ADR-0033.
type CPUConsumerKind string

// The consumer kinds of ADR-0033 section 2. process_group belongs to the
// later path (d) and is deliberately absent from the first version.
const (
	CPUConsumerSystemdUnit  CPUConsumerKind = "systemd_unit"
	CPUConsumerSystemdSlice CPUConsumerKind = "systemd_slice"
	CPUConsumerUserSlice    CPUConsumerKind = "user_slice"
	CPUConsumerContainer    CPUConsumerKind = "container"
	CPUConsumerVM           CPUConsumerKind = "vm"
	CPUConsumerCgroup       CPUConsumerKind = "cgroup"
)

// CPUConsumerKinds lists every CPUConsumerKind.
var CPUConsumerKinds = []CPUConsumerKind{
	CPUConsumerSystemdUnit, CPUConsumerSystemdSlice, CPUConsumerUserSlice,
	CPUConsumerContainer, CPUConsumerVM, CPUConsumerCgroup,
}

// Item attribute keys of a cpu_consumers item (ADR-0033 section 2). The
// item's ID is the cgroup path relative to the root, with the systemd
// escape untouched; its Name repeats the ID and carries nothing else.
const (
	CPUAttrKind        = "kind"
	CPUAttrResidual    = "residual"
	CPUAttrUID         = "uid"
	CPUAttrUserName    = "user_name"
	CPUAttrContainerID = "container_id"
	CPUAttrCores       = "cores"
	CPUAttrUserCores   = "user_cores"
	CPUAttrSystemCores = "system_cores"
)

// Header attribute keys of a cpu_consumers snapshot (ADR-0033 section 4),
// besides window_start and window_end.
const (
	CPUAttrOnlineCPUs        = "online_cpus"
	CPUAttrHostBusyCores     = "host_busy_cores"
	CPUAttrListedCores       = "listed_cores"
	CPUAttrOtherCores        = "other_cores"
	CPUAttrUnattributedCores = "unattributed_cores"
	CPUAttrSource            = "source"
	CPUAttrCoverage          = "coverage"
	CPUAttrCoverageReason    = "coverage_reason"
)

// CPUConsumerItemAttrs is the closed list of attributes a cpu_consumers
// item may carry. Nothing else leaves the host: no cmdline, environ, exe,
// cwd, PID or GECOS (ADR-0033 section 2). A test pins this list.
var CPUConsumerItemAttrs = []string{
	CPUAttrKind, CPUAttrResidual, CPUAttrUID, CPUAttrUserName,
	CPUAttrContainerID, CPUAttrCores, CPUAttrUserCores, CPUAttrSystemCores,
}

// CPUConsumersHeaderAttrs is the closed list of header attributes of a
// cpu_consumers snapshot (ADR-0033 section 4).
var CPUConsumersHeaderAttrs = []string{
	AttrWindowStart, AttrWindowEnd, CPUAttrOnlineCPUs, CPUAttrHostBusyCores,
	CPUAttrListedCores, CPUAttrOtherCores, CPUAttrUnattributedCores,
	CPUAttrSource, CPUAttrCoverage, CPUAttrCoverageReason,
}

// Coverage values and reasons of a cpu_consumers snapshot (ADR-0033
// sections 3 and 4).
const (
	CPUCoverageFull      = "full"
	CPUCoveragePartial   = "partial"
	CPUCoverageTruncated = "truncated"

	CPUCoverageReasonInconsistentWindow = "inconsistent_window"
	CPUCoverageReasonUnreadableCgroup   = "unreadable_cgroup"
	CPUCoverageReasonCgroupLimit        = "cgroup_limit"
)

// CPUConsumersSource is the only source of the first version.
const CPUConsumersSource = "cgroup2"

// CPUConsumersTopN is how many consumers a snapshot lists, and
// CPUConsumersSummaryTopN how many the /v1/summary extract keeps
// (ADR-0033, owner decision 1).
const (
	CPUConsumersTopN        = 10
	CPUConsumersSummaryTopN = 3
)

// Hub-side bounds of a cpu_consumers snapshot. The hub does not trust the
// agent for them (ADR-0005): a snapshot outside any bound is rejected whole.
const (
	// CPUConsumersMaxItems is the 512-cgroup cap of ADR-0033 section 3.
	CPUConsumersMaxItems = 512
	// CPUConsumersMaxIDBytes is the id limit of ADR-0033 section 2; the
	// item's name repeats the id and has the same limit.
	CPUConsumersMaxIDBytes = 255
	// CPUConsumersMaxOnlineCPUs is above any CPU count Linux supports
	// (NR_CPUS is at most 8192 on x86-64 MAXSMP).
	CPUConsumersMaxOnlineCPUs = 16384
	// CPUConsumersCoreSlack bounds every core figure of a snapshot to
	// online_cpus × CPUConsumersCoreSlack. Measured correctly no figure
	// passes online_cpus (ADR-0033 section 4); the slack only absorbs
	// rounding and the non-atomic reads of section 4.
	CPUConsumersCoreSlack = 2
	// CPUConsumersMaxCores is the absolute cap of any core figure,
	// whatever online_cpus says.
	CPUConsumersMaxCores = CPUConsumersMaxOnlineCPUs * CPUConsumersCoreSlack
)

// ParseCPUCores parses one decimal core figure of a cpu_consumers snapshot.
// It rejects what strconv.ParseFloat lets through but no measurement can
// produce: NaN, infinities, negatives and anything above max.
func ParseCPUCores(raw string, max float64) (float64, bool) {
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > max {
		return 0, false
	}
	return f, true
}

// validateCPUConsumers checks the bounds above. The header's core figures
// and every item's cores are required; an item's user_cores and
// system_cores are checked when present.
func (inv Inventory) validateCPUConsumers() error {
	if len(inv.Items) > CPUConsumersMaxItems {
		return fmt.Errorf("%d items, more than %d", len(inv.Items), CPUConsumersMaxItems)
	}
	cpus, err := strconv.Atoi(inv.Attrs[CPUAttrOnlineCPUs])
	if err != nil || cpus < 1 || cpus > CPUConsumersMaxOnlineCPUs {
		return fmt.Errorf("%s %q is not between 1 and %d", CPUAttrOnlineCPUs, inv.Attrs[CPUAttrOnlineCPUs], CPUConsumersMaxOnlineCPUs)
	}
	max := float64(cpus * CPUConsumersCoreSlack)
	for _, key := range []string{CPUAttrHostBusyCores, CPUAttrListedCores, CPUAttrOtherCores, CPUAttrUnattributedCores} {
		if _, ok := ParseCPUCores(inv.Attrs[key], max); !ok {
			return fmt.Errorf("header %s %q is not a core figure between 0 and %g", key, inv.Attrs[key], max)
		}
	}
	for i, it := range inv.Items {
		if len(it.ID) > CPUConsumersMaxIDBytes || len(it.Name) > CPUConsumersMaxIDBytes {
			return fmt.Errorf("item %d: id or name longer than %d bytes", i, CPUConsumersMaxIDBytes)
		}
		for _, key := range []string{CPUAttrCores, CPUAttrUserCores, CPUAttrSystemCores} {
			raw, present := it.Attrs[key]
			if !present && key != CPUAttrCores {
				continue
			}
			if _, ok := ParseCPUCores(raw, max); !ok {
				return fmt.Errorf("item %d: %s %q is not a core figure between 0 and %g", i, key, raw, max)
			}
		}
	}
	return nil
}
