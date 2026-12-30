// SPDX-License-Identifier: Apache-2.0

package schema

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
