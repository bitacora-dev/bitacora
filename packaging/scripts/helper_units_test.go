// SPDX-License-Identifier: Apache-2.0

package scripts

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// helperUnits are the timer-driven root helpers that publish one entry into
// the inbound spool (ADR-0005), with the capability bounding set each one is
// allowed. An empty set means the unit does not restrict capabilities.
var helperUnits = map[string]string{
	"bitacora-smart.service": "CAP_SYS_RAWIO CAP_SYS_ADMIN",
	"bitacora-vpn.service":   "CAP_NET_ADMIN",
	"bitacora-dnf.service":   "",
}

func TestHelperUnits_CanPublishToTheProvisionedSpool(t *testing.T) {
	// /var/lib/bitacora is bitacora:bitacora 0750 and the spool is
	// root:bitacora 0750 without setgid (see provision-user.sh). A root helper
	// without CAP_DAC_OVERRIDE can only traverse the state directory through
	// the bitacora group, and only a bitacora primary group makes the entries
	// it creates group-readable by the agent.
	for name, caps := range helperUnits {
		unit := readUnit(t, name)
		assertSingle(t, name, unit, "User", "root")
		assertSingle(t, name, unit, "Group", "bitacora")
		assertSingle(t, name, unit, "ReadWritePaths", "/var/lib/bitacora/spool")
		if caps == "" {
			if got, ok := unit["CapabilityBoundingSet"]; ok {
				t.Errorf("%s: CapabilityBoundingSet = %q, want none", name, got)
			}
		} else {
			assertSingle(t, name, unit, "CapabilityBoundingSet", caps)
		}
	}
}

func TestOneshotUnits_BoundStartupWithADirectiveSystemdHonours(t *testing.T) {
	// systemd ignores RuntimeMaxSec= for Type=oneshot ("has no effect in
	// combination with Type=oneshot. Ignoring."): the start timeout is what
	// bounds a oneshot unit.
	entries, err := os.ReadDir("../systemd")
	if err != nil {
		t.Fatalf("reading packaging/systemd: %v", err)
	}
	checked := 0
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".service") {
			continue
		}
		unit := readUnit(t, e.Name())
		if len(unit["Type"]) != 1 || unit["Type"][0] != "oneshot" {
			continue
		}
		checked++
		if got, ok := unit["RuntimeMaxSec"]; ok {
			t.Errorf("%s: RuntimeMaxSec = %q is ignored for Type=oneshot", e.Name(), got)
		}
		if len(unit["TimeoutStartSec"]) != 1 {
			t.Errorf("%s: want exactly one TimeoutStartSec, got %q", e.Name(), unit["TimeoutStartSec"])
		}
	}
	if checked == 0 {
		t.Fatal("no Type=oneshot unit found in packaging/systemd")
	}
}

func readUnit(t *testing.T, name string) map[string][]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "systemd", name))
	if err != nil {
		t.Fatalf("reading %s: %v", name, err)
	}
	unit := make(map[string][]string)
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") || strings.HasPrefix(line, "[") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		unit[key] = append(unit[key], strings.TrimSpace(value))
	}
	return unit
}

func assertSingle(t *testing.T, name string, unit map[string][]string, key, want string) {
	t.Helper()
	got := unit[key]
	if len(got) != 1 || got[0] != want {
		t.Errorf("%s: %s = %q, want exactly %q", name, key, got, want)
	}
}
