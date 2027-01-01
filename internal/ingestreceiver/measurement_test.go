package ingestreceiver

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

func cpuConsumersProto(hostID string, windowEnd time.Time, topID string) *bitacorapb.Inventory {
	return &bitacorapb.Inventory{
		HostId: hostID, Kind: string(schema.InventoryCPUConsumers), ReportedAtMs: windowEnd.UnixMilli(), Schema: 1,
		Attrs: map[string]string{
			schema.AttrWindowStart: windowEnd.Add(-30 * time.Second).UTC().Format(time.RFC3339Nano),
			schema.AttrWindowEnd:   windowEnd.UTC().Format(time.RFC3339Nano),
			"online_cpus":          "4", "host_busy_cores": "2.500", "listed_cores": "2.000",
			"other_cores": "0.000", "unattributed_cores": "0.500", "source": "cgroup2", "coverage": "full",
		},
		Items: []*bitacorapb.InventoryItem{{Id: topID, Name: topID, Attrs: map[string]string{"kind": "systemd_unit", "cores": "2.000"}}},
	}
}

func receiveInventory(t *testing.T, r *Receiver, inv *bitacorapb.Inventory) {
	t.Helper()
	batch := &bitacorapb.Batch{BatchId: inv.GetAttrs()[schema.AttrWindowEnd], HostId: "host-a", Inventories: []*bitacorapb.Inventory{inv}}
	if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
		t.Fatalf("ReceiveBatch: %v", err)
	}
}

// An agent that boots with its clock a day ahead publishes snapshots the
// hub rejects (they would pin the host's row for a day); once NTP corrects
// the clock, the next snapshot is stored at once (ADR-0033 review, MUST 1).
func TestReceiveBatch_ClockAheadAgentRecoversAfterCorrection(t *testing.T) {
	store := newRelationalStore(t)
	logs, _ := newLogStore(t)
	r := New(newMetricStore(t), store, logs, WithInventoryUpserter(store))
	now := time.Now().UTC()
	r.now = func() time.Time { return now }

	receiveInventory(t, r, cpuConsumersProto("host-a", now.Add(24*time.Hour), "system.slice/clock-ahead.service"))
	if _, ok, err := store.GetInventory(context.Background(), "host-a", schema.InventoryCPUConsumers); err != nil || ok {
		t.Fatalf("a snapshot from a day ahead was stored: ok=%v err=%v", ok, err)
	}
	events, err := store.ListEvents(context.Background(), now.Add(-time.Minute), now.Add(time.Minute), "host-a")
	if err != nil {
		t.Fatal(err)
	}
	rejected := false
	for _, e := range events {
		if e.Type == "ingest.validation_rejected" && e.Attrs["data_kind"] == "inventory" {
			rejected = true
		}
	}
	if !rejected {
		t.Fatalf("no validation rejection recorded for the future snapshot: %+v", events)
	}

	receiveInventory(t, r, cpuConsumersProto("host-a", now.Add(-time.Second), "system.slice/corrected.service"))
	got, ok, err := store.GetInventory(context.Background(), "host-a", schema.InventoryCPUConsumers)
	if err != nil || !ok || got.Items[0].ID != "system.slice/corrected.service" {
		t.Fatalf("corrected snapshot not stored: ok=%v err=%v got=%+v", ok, err, got)
	}
}

// A hostile agent with its own token cannot store a far-future window,
// nor replace a good snapshot with one.
func TestReceiveBatch_RejectsFarFutureWindow(t *testing.T) {
	store := newRelationalStore(t)
	logs, _ := newLogStore(t)
	r := New(newMetricStore(t), store, logs, WithInventoryUpserter(store))
	now := time.Now().UTC()
	r.now = func() time.Time { return now }

	receiveInventory(t, r, cpuConsumersProto("host-a", now, "system.slice/good.service"))
	far := time.Date(9999, 12, 31, 23, 59, 30, 0, time.UTC)
	receiveInventory(t, r, cpuConsumersProto("host-a", far, "system.slice/hostile.service"))
	got, ok, err := store.GetInventory(context.Background(), "host-a", schema.InventoryCPUConsumers)
	if err != nil || !ok || got.Items[0].ID != "system.slice/good.service" {
		t.Fatalf("far-future snapshot replaced the good one: ok=%v err=%v got=%+v", ok, err, got)
	}
}

// Hostile figures and oversized lists are rejected whole at ingest.
func TestReceiveBatch_RejectsHostileCPUConsumers(t *testing.T) {
	store := newRelationalStore(t)
	logs, _ := newLogStore(t)
	r := New(newMetricStore(t), store, logs, WithInventoryUpserter(store))
	now := time.Now().UTC()
	r.now = func() time.Time { return now }

	for name, mutate := range map[string]func(*bitacorapb.Inventory){
		"NaN cores":   func(i *bitacorapb.Inventory) { i.Items[0].Attrs["cores"] = "NaN" },
		"1e300 busy":  func(i *bitacorapb.Inventory) { i.Attrs["host_busy_cores"] = "1e300" },
		"513 items":   func(i *bitacorapb.Inventory) { i.Items = make([]*bitacorapb.InventoryItem, 513); fillItems(i.Items) },
		"256-byte id": func(i *bitacorapb.Inventory) { i.Items[0].Id = string(make([]byte, 256)) },
	} {
		inv := cpuConsumersProto("host-a", now, "system.slice/"+name)
		mutate(inv)
		receiveInventory(t, r, inv)
		if _, ok, err := store.GetInventory(context.Background(), "host-a", schema.InventoryCPUConsumers); err != nil || ok {
			t.Fatalf("%s: hostile snapshot stored: ok=%v err=%v", name, ok, err)
		}
	}
}

func fillItems(items []*bitacorapb.InventoryItem) {
	for i := range items {
		items[i] = &bitacorapb.InventoryItem{Id: "system.slice/u.service", Name: "u", Attrs: map[string]string{"kind": "systemd_unit", "cores": "0.001"}}
	}
}

func TestReceiveBatch_BackwardsClockDiagnosticIsRateLimited(t *testing.T) {
	for _, engine := range []string{"sqlite", "postgres"} {
		t.Run(engine, func(t *testing.T) {
			var store storage.Relational
			if engine == "sqlite" {
				store = newRelationalStore(t)
			} else {
				dsn := os.Getenv("BITACORA_TEST_POSTGRES_DSN")
				if dsn == "" {
					t.Skip("BITACORA_TEST_POSTGRES_DSN not set")
				}
				db, err := sql.Open("pgx", dsn)
				if err != nil {
					t.Fatal(err)
				}
				schemaName := fmt.Sprintf("measurement_test_%d", time.Now().UnixNano())
				if _, err := db.Exec("CREATE SCHEMA " + schemaName); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_, err := db.Exec("DROP SCHEMA " + schemaName + " CASCADE")
					if err != nil {
						t.Error(err)
					}
					db.Close()
				})
				parsed, err := url.Parse(dsn)
				if err != nil {
					t.Fatal(err)
				}
				q := parsed.Query()
				q.Set("search_path", schemaName)
				parsed.RawQuery = q.Encode()
				pg, err := storage.NewPostgresStore(parsed.String())
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { pg.Close() })
				store = pg
			}
			logs, _ := newLogStore(t)
			r := New(newMetricStore(t), store, logs, WithInventoryUpserter(store))
			now := time.Now().UTC()
			r.now = func() time.Time { return now }
			receiveInventory(t, r, cpuConsumersProto("host-a", now.Add(-time.Minute), "system.slice/stored.service"))
			for i := 0; i < 2; i++ {
				receiveInventory(t, r, cpuConsumersProto("host-a", now.Add(-time.Hour), "system.slice/old.service"))
			}
			got, ok, err := store.GetInventory(context.Background(), "host-a", schema.InventoryCPUConsumers)
			if err != nil || !ok || got.Items[0].ID != "system.slice/stored.service" {
				t.Fatalf("stored snapshot changed: %+v %v", got, err)
			}
			events, err := store.ListEvents(context.Background(), now.Add(-time.Minute), now.Add(time.Minute), "host-a")
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			for _, e := range events {
				if e.Type == "ingest.validation_rejected" && e.Attrs["reason"] == "measurement window substantially older than stored snapshot" {
					n++
				}
			}
			if n != 1 {
				t.Fatalf("got %d diagnostics, want one: %+v", n, events)
			}
		})
	}
}
