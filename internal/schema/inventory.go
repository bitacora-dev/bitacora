// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"errors"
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
	// InventoryCPUConsumers is who consumed the CPU over the last window
	// (ADR-0033): the top consumers by cgroup v2, in cores. It is the first
	// measurement inventory (see IsMeasurement); its closed field lists are
	// in cpuconsumers.go.
	InventoryCPUConsumers InventoryKind = "cpu_consumers"
)

// Header attributes every measurement inventory carries (ADR-0033,
// amendment 1 to ADR-0015). RFC 3339 instants on the agent's clock.
const (
	AttrWindowStart = "window_start"
	AttrWindowEnd   = "window_end"
)

// measurementKinds are the kinds whose items carry a measure over a
// declared window instead of declarative state (ADR-0033, amendment 1 to
// ADR-0015). They are resent every cycle, only the latest snapshot is
// kept, and they are never treated as history: the agent buffer keeps at
// most one pending snapshot per kind and the hub ignores a snapshot whose
// window ends before the stored one (amendment 6, to ADR-0008).
var measurementKinds = map[InventoryKind]bool{
	InventoryCPUConsumers: true,
}

// IsMeasurement reports whether k is a measurement inventory.
func (k InventoryKind) IsMeasurement() bool { return measurementKinds[k] }

// KeepsHeader reports whether the hub stores and serves the snapshot header
// (Inventory.Attrs) of kind k: every measurement inventory, and the
// unraid_user_script inventory, whose header carries only its closed
// "degraded" set (ADR-0034). Every other declarative kind reads back without
// a header, as before ADR-0033.
func (k InventoryKind) KeepsHeader() bool {
	return measurementKinds[k] || k == InventoryUnraidUserScript
}

// StoredHeader is the part of the snapshot header the hub stores: the whole
// header of a measurement inventory, only the "degraded" key of an
// unraid_user_script one (its only header attribute, ADR-0034), and nothing
// for every other kind.
func (inv Inventory) StoredHeader() Labels {
	switch {
	case inv.Kind == InventoryUnraidUserScript:
		if v, ok := inv.Attrs[UserScriptsHeaderDegraded]; ok {
			return Labels{UserScriptsHeaderDegraded: v}
		}
		return Labels{}
	case inv.Kind.KeepsHeader():
		return inv.Attrs
	}
	return nil
}

// InventoryItem is one entry of an Inventory snapshot — one share, one VM,
// one user, one outdated package. Attrs is free-form per Kind, same
// philosophy as Job.Stats (ADR-0010): canonical keys when they exist,
// free otherwise.
type InventoryItem struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Attrs Labels `json:"attrs,omitempty"`
}

// Inventory is a snapshot of list-shaped data (ADR-0015): the
// fourth canonical data shape alongside Metric, Event and LogLine, for
// data that's neither a time series nor a discrete occurrence. Resent in
// full each time it's collected — a receiver replaces its stored copy for
// (HostID, Kind), it never appends, same as the capability manifest
// (ADR-0004).
//
// Attrs is the snapshot header. Declarative inventories leave it empty; a
// measurement inventory (IsMeasurement) must carry window_start and
// window_end in it, plus whatever its own ADR lists.
type Inventory struct {
	HostID     string          `json:"host_id"`
	Kind       InventoryKind   `json:"kind"`
	ReportedAt time.Time       `json:"reported_at"`
	Schema     int             `json:"schema"`
	Attrs      Labels          `json:"attrs,omitempty"`
	Items      []InventoryItem `json:"items"`
}

// WindowEnd returns the end of a measurement inventory's window. ok is
// false for a declarative inventory or a header without a parseable
// window_end.
func (inv Inventory) WindowEnd() (time.Time, bool) {
	if !inv.Kind.IsMeasurement() {
		return time.Time{}, false
	}
	end, err := time.Parse(time.RFC3339Nano, inv.Attrs[AttrWindowEnd])
	if err != nil {
		return time.Time{}, false
	}
	return end, true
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
	if inv.Kind.IsMeasurement() {
		return inv.validateWindow()
	}
	return nil
}

func (inv Inventory) validateWindow() error {
	var bounds [2]time.Time
	for i, field := range []string{AttrWindowStart, AttrWindowEnd} {
		raw, ok := inv.Attrs[field]
		if !ok || raw == "" {
			return fmt.Errorf("inventory %q/%q: measurement inventory requires %s", inv.HostID, inv.Kind, field)
		}
		ts, err := time.Parse(time.RFC3339Nano, raw)
		if err != nil {
			return fmt.Errorf("inventory %q/%q: %s: %w", inv.HostID, inv.Kind, field, err)
		}
		bounds[i] = ts
	}
	if bounds[1].Before(bounds[0]) {
		return fmt.Errorf("inventory %q/%q: window_end is before window_start", inv.HostID, inv.Kind)
	}
	return nil
}

// MeasurementClockSkew is how far ahead of the hub's clock a measurement
// window may end. One collection interval of the 30 s class absorbs a
// lagging NTP sync or batch transit without letting a clock that runs
// ahead pin a future snapshot (ADR-0033 section 4).
const MeasurementClockSkew = 30 * time.Second

// MeasurementMaxWindow is the longest measurement window the hub accepts:
// three 30 s intervals, the same three intervals after which a snapshot is
// stale (ADR-0033 section 5). The agent starts a new baseline instead of
// publishing a longer window.
const MeasurementMaxWindow = 90 * time.Second

// ErrMeasurementFromFuture is wrapped by ValidateForIngest when a
// measurement window ends after the hub's clock plus MeasurementClockSkew.
var ErrMeasurementFromFuture = errors.New("measurement window ends in the future")

// ValidateForIngest is Validate plus the limits the hub enforces on an
// untrusted agent's unraid_user_script inventory (ADR-0034 section 3, see
// validateUnraidUserScripts) and measurement inventory, as of now on the hub's clock:
// the window must not end after now+MeasurementClockSkew nor last longer
// than MeasurementMaxWindow, and a cpu_consumers snapshot must respect the
// bounds of ADR-0033 (see validateCPUConsumers). A declarative inventory
// only needs Validate. A rejected snapshot is dropped whole, never
// truncated, so what is stored is always exactly what the agent measured.
func (inv Inventory) ValidateForIngest(now time.Time) error {
	if err := inv.Validate(); err != nil {
		return err
	}
	if inv.Kind == InventoryUnraidUserScript {
		if err := inv.validateUnraidUserScripts(); err != nil {
			return fmt.Errorf("inventory %q/%q: %w", inv.HostID, inv.Kind, err)
		}
		return nil
	}
	if !inv.Kind.IsMeasurement() {
		return nil
	}
	// Validate already parsed both bounds.
	start, _ := time.Parse(time.RFC3339Nano, inv.Attrs[AttrWindowStart])
	end, _ := time.Parse(time.RFC3339Nano, inv.Attrs[AttrWindowEnd])
	if end.After(now.Add(MeasurementClockSkew)) {
		return fmt.Errorf("inventory %q/%q: window_end %s is more than %s after the hub clock %s: %w",
			inv.HostID, inv.Kind, end.UTC().Format(time.RFC3339), MeasurementClockSkew, now.UTC().Format(time.RFC3339), ErrMeasurementFromFuture)
	}
	if end.Sub(start) > MeasurementMaxWindow {
		return fmt.Errorf("inventory %q/%q: window of %s is longer than %s", inv.HostID, inv.Kind, end.Sub(start), MeasurementMaxWindow)
	}
	if inv.Kind == InventoryCPUConsumers {
		if err := inv.validateCPUConsumers(); err != nil {
			return fmt.Errorf("inventory %q/%q: %w", inv.HostID, inv.Kind, err)
		}
	}
	return nil
}
