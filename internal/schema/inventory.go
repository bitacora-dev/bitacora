// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"fmt"
	"time"
)

// InventoryKind identifies what an Inventory snapshot lists. New kinds are
// added as the project's surface grows (ADR-0015, ADR-0016, ADR-0017) —
// this isn't a closed set enforced by Validate, since a future kind
// shouldn't require a schema package release to become valid.
type InventoryKind string

// Known InventoryKind values, documented for discoverability. Consumers
// should tolerate an unknown kind (a newer agent talking to an older hub,
// or vice versa) rather than reject it.
const (
	InventoryShare            InventoryKind = "share"
	InventoryVM               InventoryKind = "vm"
	InventoryUser             InventoryKind = "user"
	InventoryVPNTunnel        InventoryKind = "vpn_tunnel"
	InventoryUPS              InventoryKind = "ups"
	InventoryHardwareIdentity InventoryKind = "hardware_identity"
	InventoryCPUTopology      InventoryKind = "cpu_topology"
	InventoryPackageUpdate    InventoryKind = "package_update"
	// InventoryDisk is one member disk of an array (or any real mounted
	// filesystem), for the per-disk breakdown ADR-0016 asks for instead
	// of a single global percentage.
	InventoryDisk InventoryKind = "disk"
	// InventoryShareUsage is the periodic, low-frequency "how much does
	// this share actually occupy" measurement (ADR-0016) — a separate
	// Inventory kind from InventoryShare rather than an extra attr on it,
	// since the two are collected on very different cadences (share
	// *definitions* change rarely and are cheap to reread; share *usage*
	// needs a full directory walk and is expensive) and Inventory's
	// replace-the-whole-snapshot semantics means whichever collector
	// wrote last would otherwise silently erase the other's fields.
	InventoryShareUsage InventoryKind = "share_usage"
	// InventoryDockerContainer is the per-container state, health, image
	// and creation instant the docker collector reads through
	// docker-socket-proxy (ADR-0005 lists exactly this metadata as the
	// proxy's reason to exist).
	//
	// It is an Inventory rather than a metric series because that is the
	// shape the data has: a container's state is a declarative list
	// entry, not a number sampled over time, and ADR-0006 caps a host at
	// 2000 active series — one series per container per state would spend
	// that budget on encoding a word as a number. The snapshot's
	// replace-in-full semantics also match the question being asked:
	// "which containers exist right now, and what is each one doing".
	InventoryDockerContainer InventoryKind = "docker_container"
	// InventoryScheduledJob is one job the operator declared they want
	// watched (ADR-0030): item ID and Name are the job name (the same one
	// bitacora-run --job reports), attrs every_seconds and grace_seconds
	// carry the declared cadence. It holds no command and no path.
	InventoryScheduledJob InventoryKind = "scheduled_job"
	// InventorySystemdTimer and InventorySystemdService are every timer and
	// every service systemd knows on the host, discovered over the system
	// bus without any configuration (ADR-0031). Item ID and Name are the
	// unit name. Both carry description, load_state, active_state,
	// sub_state, fragment_path and origin ("operator" for
	// /etc/systemd/system, "vendor" for /usr/lib/systemd/system and
	// /lib/systemd/system, "other" otherwise); the agent publishes all of
	// them and the hub decides what to show. Timers add unit (the one they
	// trigger), calendar, monotonic, last_trigger, next_elapse and
	// persistent; services add type, result, exec_main_start,
	// exec_main_exit, exec_main_status, invocation_id and control_group.
	// Instants are RFC 3339 in UTC; an attribute systemd did not report, or
	// an instant that never happened, is absent rather than empty.
	InventorySystemdTimer   InventoryKind = "systemd_timer"
	InventorySystemdService InventoryKind = "systemd_service"
)

// InventoryItem is one entry of an Inventory snapshot — one share, one VM,
// one user, one outdated package. Attrs is free-form per Kind, same
// philosophy as Job.Stats (ADR-0010): canonical keys when they exist,
// free otherwise.
type InventoryItem struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Attrs Labels `json:"attrs,omitempty"`
}

// Inventory is a declarative snapshot of list-shaped data (ADR-0015): the
// fourth canonical data shape alongside Metric, Event and LogLine, for
// data that's neither a time series nor a discrete occurrence. Resent in
// full each time it's collected — a receiver replaces its stored copy for
// (HostID, Kind), it never appends, same as the capability manifest
// (ADR-0004).
type Inventory struct {
	HostID     string          `json:"host_id"`
	Kind       InventoryKind   `json:"kind"`
	ReportedAt time.Time       `json:"reported_at"`
	Schema     int             `json:"schema"`
	Items      []InventoryItem `json:"items"`
}

// Validate enforces the required fields. Items may be empty — an empty
// share list on a host with no shares configured is a valid, meaningful
// snapshot, not an error.
func (inv Inventory) Validate() error {
	if err := ValidateHostID(inv.HostID); err != nil {
		return fmt.Errorf("inventory: %w", err)
	}
	if inv.Kind == "" {
		return fmt.Errorf("inventory %q: kind is required", inv.HostID)
	}
	if inv.ReportedAt.IsZero() {
		return fmt.Errorf("inventory %q/%q: reported_at is required", inv.HostID, inv.Kind)
	}
	if inv.Schema < 1 {
		return fmt.Errorf("inventory %q/%q: schema must be >= 1", inv.HostID, inv.Kind)
	}
	for i, item := range inv.Items {
		if item.ID == "" {
			return fmt.Errorf("inventory %q/%q: item %d: id is required", inv.HostID, inv.Kind, i)
		}
	}
	return nil
}
