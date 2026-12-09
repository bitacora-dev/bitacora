package systemd

import "testing"

func TestUnitFileStatePublished(t *testing.T) {
	props := parseUnitProps(map[string]any{"UnitFileState": "disabled"})
	st := &unitState{unitLoaded: true, unit: props}
	if got := commonAttrs(st)["unit_file_state"]; got != "disabled" {
		t.Fatalf("got %q", got)
	}
}

func TestActiveSincePublished(t *testing.T) {
	st := &unitState{unitLoaded: true, unit: unitProps{InactiveExit: 1765000000000000}}
	if got := commonAttrs(st)["active_since"]; got == "" {
		t.Fatal("missing active_since")
	}
}
