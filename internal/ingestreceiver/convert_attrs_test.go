package ingestreceiver

import (
	"testing"

	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

func TestProtoToInventoryKeepsHeaderAttrs(t *testing.T) {
	got := protoToInventory(&bitacorapb.Inventory{
		HostId: "01J8X0000000000000000000", Kind: "cpu_consumers", ReportedAtMs: 1, Schema: 1,
		Attrs: map[string]string{"window_start": "2026-12-30T10:00:00Z", "window_end": "2026-12-30T10:00:30Z"},
	})
	if got.Attrs["window_end"] != "2026-12-30T10:00:30Z" || got.Attrs["window_start"] != "2026-12-30T10:00:00Z" {
		t.Fatalf("header attrs lost: %v", got.Attrs)
	}
	if plain := protoToInventory(&bitacorapb.Inventory{HostId: "h", Kind: "share"}); plain.Attrs != nil {
		t.Fatalf("declarative inventory should keep a nil header, got %v", plain.Attrs)
	}
}
