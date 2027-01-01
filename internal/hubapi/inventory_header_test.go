package hubapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
)

// ADR-0033 review, SHOULD 3: the snapshot header is a measurement
// inventory's. A declarative inventory stored through the real store
// serves exactly the same GET /v1/inventory body whether or not the agent
// sent attrs with it, and that body has no attrs key, as before ADR-0033.
func TestHandleInventory_DeclarativeOutputUnchangedByHeaderAttrs(t *testing.T) {
	reported := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	body := func(t *testing.T, kind schema.InventoryKind, attrs schema.Labels) []byte {
		t.Helper()
		store, err := storage.NewSQLiteStore(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		inv := schema.Inventory{
			HostID: "host-a", Kind: kind, ReportedAt: reported, Schema: schema.CurrentSchemaVersion, Attrs: attrs,
			Items: []schema.InventoryItem{{ID: "item-1", Name: "lab-item", Attrs: schema.Labels{"state": "running"}}},
		}
		if err := store.UpsertInventory(context.Background(), inv); err != nil {
			t.Fatal(err)
		}
		srv := &Server{Metrics: &fakeMetrics{}, Events: &fakeEvents{}, Inventories: store}
		req := httptest.NewRequest(http.MethodGet, "/v1/inventory?host_id=host-a&kind="+string(kind), nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/inventory: %d %s", rec.Code, rec.Body.String())
		}
		return rec.Body.Bytes()
	}
	for _, kind := range []schema.InventoryKind{schema.InventoryShare, schema.InventoryDockerContainer, schema.InventoryDisk} {
		t.Run(string(kind), func(t *testing.T) {
			plain := body(t, kind, nil)
			withAttrs := body(t, kind, schema.Labels{"window_end": reported.Format(time.RFC3339), "unexpected": "value"})
			if string(plain) != string(withAttrs) {
				t.Fatalf("header attrs changed the output:\n%s\n%s", plain, withAttrs)
			}
			var keys map[string]json.RawMessage
			if err := json.Unmarshal(plain, &keys); err != nil {
				t.Fatal(err)
			}
			if _, ok := keys["attrs"]; ok {
				t.Fatalf("declarative inventory serves an attrs key: %s", plain)
			}
		})
	}
}
