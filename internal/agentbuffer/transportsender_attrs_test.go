package agentbuffer

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// A measurement inventory's header (ADR-0033: window_start, window_end and
// the totals) travels in Inventory.Attrs; losing it on the wire would make
// every cpu_consumers snapshot invalid at the hub.
func TestInventoryToProtoCarriesHeaderAttrs(t *testing.T) {
	inv := schema.Inventory{
		HostID: "01J8X0000000000000000000", Kind: schema.InventoryCPUConsumers,
		ReportedAt: time.Date(2026, 12, 30, 10, 0, 30, 0, time.UTC), Schema: 1,
		Attrs: schema.Labels{"window_start": "2026-12-30T10:00:00Z", "window_end": "2026-12-30T10:00:30Z"},
		Items: []schema.InventoryItem{{ID: "init.scope", Name: "init.scope", Attrs: schema.Labels{"cores": "0.010"}}},
	}
	pb := inventoryToProto(&inv)
	if pb.GetAttrs()["window_end"] != "2026-12-30T10:00:30Z" || pb.GetAttrs()["window_start"] != "2026-12-30T10:00:00Z" {
		t.Fatalf("header attrs lost: %v", pb.GetAttrs())
	}

	inv.Attrs = nil
	if got := inventoryToProto(&inv).GetAttrs(); len(got) != 0 {
		t.Fatalf("declarative inventory grew header attrs: %v", got)
	}
}
