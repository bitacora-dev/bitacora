// Package smarthelper implements the bitacora-smart helper's logic
// (ADR-0005): read S.M.A.R.T. data for every block device and hand it back
// for the caller to write to the spool. Device listing and command
// execution are injected so this is testable without real disks or a real
// smartctl binary.
package smarthelper

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// DeviceLister returns the block device names to query (e.g. "sda",
// "nvme0n1"), enumerated from /sys/block — never from a request or any
// externally supplied value (ADR-0012: only device names sourced from
// enumeration are an acceptable exec argument).
type DeviceLister func() ([]string, error)

// CommandRunner runs `smartctl --json -a /dev/<device>` for one device and
// returns its raw JSON stdout.
type CommandRunner func(ctx context.Context, device string) ([]byte, error)

// Result is the "data" payload written into the spool entry.
type Result struct {
	Devices    map[string]json.RawMessage `json:"devices"`
	SpinStates map[string]string          `json:"spin_states,omitempty"`
}

// Run lists devices and queries each one. A failure on a single device is
// collected as a non-fatal error, not a reason to abort the rest — one dead
// or timing-out disk shouldn't blind the report on every other one.
func Run(ctx context.Context, list DeviceLister, run CommandRunner) (Result, []string) {
	devices, err := list()
	if err != nil {
		return Result{Devices: map[string]json.RawMessage{}}, []string{fmt.Sprintf("listing devices: %v", err)}
	}

	result := Result{Devices: make(map[string]json.RawMessage, len(devices)), SpinStates: make(map[string]string, len(devices))}
	var errs []string

	for _, device := range devices {
		out, err := run(ctx, device)
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", device, err))
			continue
		}
		if !json.Valid(out) {
			errs = append(errs, fmt.Sprintf("%s: smartctl did not return valid JSON", device))
			continue
		}
		result.Devices[device] = json.RawMessage(out)
		// Spin state is reported only when smartctl states it. Absent is not
		// "active": unsupported or ambiguous replies leave the device out.
		if state := spinState(out); state != "" {
			result.SpinStates[device] = state
		}
	}

	return result, errs
}

// spinState decides from smartctl's `power_mode` JSON value, never from a
// substring of the whole reply: the reply echoes its own invocation at
// smartctl.argv, which contains "standby" because of -n standby.
//
// Source: smartmontools ataprint.cpp (ataPrintMain) emits
// jglb["power_mode"] = {ata_value, name} from ATA CHECK POWER MODE when -n is
// given, with name one of SLEEP, STANDBY, STANDBY_Y, IDLE, IDLE_A/B/C,
// ACTIVE_NV_DOWN, ACTIVE_NV_UP or "ACTIVE or IDLE". Parked drives are
// SLEEP/STANDBY*, where -n standby stops (exit bit 2) before reading SMART
// data. The field is ATA-only; NVMe and SCSI replies carry none, so they, and
// any unrecognised or malformed value, yield "" (unknown).
func spinState(out []byte) string {
	var reply struct {
		PowerMode json.RawMessage `json:"power_mode"`
	}
	if json.Unmarshal(out, &reply) != nil || len(reply.PowerMode) == 0 {
		return ""
	}
	var name string
	var obj struct {
		Name string `json:"name"`
	}
	var list []struct {
		Name string `json:"name"`
	}
	switch {
	case json.Unmarshal(reply.PowerMode, &name) == nil:
	case json.Unmarshal(reply.PowerMode, &obj) == nil:
		name = obj.Name
	case json.Unmarshal(reply.PowerMode, &list) == nil && len(list) == 1:
		name = list[0].Name
	}
	switch strings.ToUpper(name) {
	case "SLEEP", "STANDBY", "STANDBY_Y":
		return "standby"
	case "IDLE", "IDLE_A", "IDLE_B", "IDLE_C", "ACTIVE_NV_DOWN", "ACTIVE_NV_UP", "ACTIVE OR IDLE":
		return "active"
	}
	return ""
}
