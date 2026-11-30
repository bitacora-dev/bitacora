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
	"regexp"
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

// spinState decides from structured fields of smartctl's JSON reply, never
// from a substring of the whole document: the reply echoes its own invocation
// at smartctl.argv, which contains "standby" because of -n standby.
//
// Decision order (first match wins):
//
//	(a) power_mode.name. smartmontools added the JSON value 'power_mode.*'
//	    (ATA only) in release 7.5 (NEWS, 2025-04-30: "smartctl '-j -n ...':
//	    New JSON values 'power_mode.*' (ATA only)"). Release 7.4 does not emit
//	    it, so it cannot be the only source. name is one of SLEEP, STANDBY,
//	    STANDBY_Y, IDLE*, ACTIVE_NV_*, "ACTIVE or IDLE".
//	(b) smartctl.messages[].string "Device is in <MODE> mode, exit(N)", emitted
//	    by ataprint.cpp (jinf, already in RELEASE_7_4) exactly when -n made
//	    smartctl skip the drive. The MODE token is parsed; only SLEEP, STANDBY
//	    and STANDBY_Y mean parked, any other mode there is unknown.
//	(c) active: an ATA device (device.protocol "ATA") whose reply carries SMART
//	    data a skipped drive cannot have (smart_status or ata_smart_attributes).
//	    With -n standby a drive that answered was by definition not parked.
//	(d) everything else (NVMe, SCSI, errors, malformed JSON) yields "":
//	    unknown, never invented.
func spinState(out []byte) string {
	var reply struct {
		PowerMode json.RawMessage `json:"power_mode"`
		Smartctl  struct {
			Messages []struct {
				String string `json:"string"`
			} `json:"messages"`
		} `json:"smartctl"`
		Device struct {
			Protocol string `json:"protocol"`
		} `json:"device"`
		SmartStatus        json.RawMessage `json:"smart_status"`
		ATASmartAttributes json.RawMessage `json:"ata_smart_attributes"`
	}
	if json.Unmarshal(out, &reply) != nil {
		return ""
	}

	if hasValue(reply.PowerMode) {
		if state := powerModeState(reply.PowerMode); state != "" {
			return state
		}
	}

	for _, m := range reply.Smartctl.Messages {
		if match := skippedModeMessage.FindStringSubmatch(m.String); match != nil {
			switch strings.ToUpper(match[1]) {
			case "SLEEP", "STANDBY", "STANDBY_Y":
				return "standby"
			}
			return ""
		}
	}

	if strings.EqualFold(reply.Device.Protocol, "ATA") && (hasValue(reply.SmartStatus) || hasValue(reply.ATASmartAttributes)) {
		return "active"
	}
	return ""
}

// skippedModeMessage matches smartctl's diagnostic for a drive skipped by -n.
var skippedModeMessage = regexp.MustCompile(`^\s*Device is in ([A-Za-z_]+(?: or [A-Za-z_]+)?) mode, exit\(\d+\)`)

func hasValue(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func powerModeState(raw json.RawMessage) string {
	var name string
	var obj struct {
		Name string `json:"name"`
	}
	var list []struct {
		Name string `json:"name"`
	}
	switch {
	case json.Unmarshal(raw, &name) == nil:
	case json.Unmarshal(raw, &obj) == nil:
		name = obj.Name
	case json.Unmarshal(raw, &list) == nil && len(list) == 1:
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
