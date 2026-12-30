package hubapi

import (
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
)

func TestSystemdSummaryRejectsEpochFromSQLite(t *testing.T) {
	db, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	for _, inv := range []schema.Inventory{
		{HostID: "lunar-host", Kind: schema.InventorySystemdTimer, ReportedAt: now, Schema: 1, Items: []schema.InventoryItem{{ID: "lunar.timer", Name: "lunar.timer", Attrs: schema.Labels{"unit": "lunar.service", "origin": "operator", "active_state": "active", "next_elapse": "1969-12-31T23:59:59Z"}}}},
		{HostID: "lunar-host", Kind: schema.InventorySystemdService, ReportedAt: now, Schema: 1, Items: []schema.InventoryItem{{ID: "lunar.service", Name: "lunar.service", Attrs: schema.Labels{"active_state": "active", "origin": "operator"}}}},
	} {
		if err := db.UpsertInventory(t.Context(), inv); err != nil {
			t.Fatal(err)
		}
	}
	jobs, _, _, err := (&Server{Inventories: db}).systemdSummary(t.Context(), "lunar-host", nil, nil, now, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].NextExpectedAt != nil {
		t.Fatalf("got %+v", jobs)
	}
}
