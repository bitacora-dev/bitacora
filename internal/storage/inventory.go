package storage

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// inventoryMigrations is SQLite-specific: unlike events, an Inventory has
// no time dimension worth sharding by month — it's a latest-only snapshot
// per (host_id, kind), so it lives in its own single, unsharded file
// rather than going through monthDB.
var inventoryMigrations = []string{
	`CREATE TABLE IF NOT EXISTS unit_visibility (host_id TEXT NOT NULL, unit TEXT NOT NULL, visible BOOLEAN NOT NULL, PRIMARY KEY (host_id, unit))`,
	`CREATE TABLE IF NOT EXISTS inventories (
		host_id     TEXT NOT NULL,
		kind        TEXT NOT NULL,
		reported_at INTEGER NOT NULL,
		schema      INTEGER NOT NULL,
		items_json  TEXT NOT NULL,
		attrs_json  TEXT,
		window_end  INTEGER,
		PRIMARY KEY (host_id, kind)
	)`,
}

// inventoryColumns are added to an inventories table created before
// ADR-0033: attrs_json is the snapshot header and window_end (Unix ms) the
// end of a measurement inventory's window, NULL for declarative kinds.
var inventoryColumns = []sqliteColumn{
	{table: "inventories", name: "attrs_json", decl: "TEXT"},
	{table: "inventories", name: "window_end", decl: "INTEGER"},
}

// inventorySelect is the column list scanInventory expects, shared by
// both backends.
const inventorySelect = `SELECT host_id, kind, reported_at, schema, items_json, attrs_json FROM inventories`

// inventoryUpsertGuard returns the ON CONFLICT ... DO UPDATE condition
// both backends use; horizon is the placeholder bound to
// inventoryGuardHorizon. Declarative inventories (window_end NULL) are
// always replaced. A measurement inventory is replaced by one whose window
// ends at the same instant or later (ADR-0033, amendment 6 to ADR-0008),
// or by any snapshot when the stored window ends after the horizon: ingest
// rejects such windows (schema.ValidateForIngest), so a stored one can only
// come from before that rule or from a hub clock that was stepped back,
// and it must not freeze the host's snapshot until the clock catches up.
// It stays one atomic statement on both engines.
func inventoryUpsertGuard(horizon string) string {
	return `WHERE excluded.window_end IS NULL OR inventories.window_end IS NULL OR excluded.window_end >= inventories.window_end OR inventories.window_end > ` + horizon
}

// inventoryGuardHorizon is the latest stored window_end (Unix ms) that may
// still block an older snapshot: the hub's clock plus the skew ingest
// accepts.
func inventoryGuardHorizon(now time.Time) int64 {
	return now.Add(schema.MeasurementClockSkew).UnixMilli()
}

// measurementReorderMargin suppresses diagnostics for ordinary reordering.
const measurementReorderMargin = time.Minute

// inventoryRow holds the values UpsertInventory binds, computed the same
// way for both backends.
type inventoryRow struct {
	items     string
	attrs     sql.NullString
	windowEnd sql.NullInt64
}

func newInventoryRow(inv schema.Inventory) (inventoryRow, error) {
	itemsJSON, err := json.Marshal(inv.Items)
	if err != nil {
		return inventoryRow{}, fmt.Errorf("marshaling items: %w", err)
	}
	row := inventoryRow{items: string(itemsJSON)}
	if header := inv.StoredHeader(); len(header) > 0 {
		attrsJSON, err := json.Marshal(header)
		if err != nil {
			return inventoryRow{}, fmt.Errorf("marshaling attrs: %w", err)
		}
		row.attrs = sql.NullString{String: string(attrsJSON), Valid: true}
	}
	if end, ok := inv.WindowEnd(); ok {
		row.windowEnd = sql.NullInt64{Int64: end.UnixMilli(), Valid: true}
	}
	return row, nil
}

// sqliteColumn is a column added after its table was first created.
// SQLite has no ADD COLUMN IF NOT EXISTS, so ensureSQLiteColumns checks
// table_info first.
type sqliteColumn struct {
	table, name, decl string
}

func ensureSQLiteColumns(db *sql.DB, columns []sqliteColumn) error {
	for _, col := range columns {
		rows, err := db.Query(`SELECT name FROM pragma_table_info(?)`, col.table)
		if err != nil {
			return fmt.Errorf("reading columns of %s: %w", col.table, err)
		}
		found := false
		for rows.Next() {
			var name string
			if err := rows.Scan(&name); err != nil {
				rows.Close()
				return err
			}
			if name == col.name {
				found = true
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if found {
			continue
		}
		if _, err := db.Exec(fmt.Sprintf(`ALTER TABLE %s ADD COLUMN %s %s`, col.table, col.name, col.decl)); err != nil {
			return fmt.Errorf("adding %s.%s: %w", col.table, col.name, err)
		}
	}
	return nil
}

// rowScanner is the common surface of *sql.Row and *sql.Rows that
// scanInventory needs — lets SQLite and PostgreSQL share one scan
// function despite querying through different row types.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanInventory(row rowScanner) (schema.Inventory, bool, error) {
	var (
		inv          schema.Inventory
		kind         string
		reportedAtMs int64
		itemsJSON    string
		attrsJSON    sql.NullString
	)
	err := row.Scan(&inv.HostID, &kind, &reportedAtMs, &inv.Schema, &itemsJSON, &attrsJSON)
	if err == sql.ErrNoRows {
		return schema.Inventory{}, false, nil
	}
	if err != nil {
		return schema.Inventory{}, false, fmt.Errorf("scanning inventory row: %w", err)
	}

	inv.Kind = schema.InventoryKind(kind)
	inv.ReportedAt = time.UnixMilli(reportedAtMs).UTC()
	if err := json.Unmarshal([]byte(itemsJSON), &inv.Items); err != nil {
		return schema.Inventory{}, false, fmt.Errorf("unmarshaling inventory items: %w", err)
	}
	if inv.Kind.KeepsHeader() && attrsJSON.Valid && attrsJSON.String != "" {
		if err := json.Unmarshal([]byte(attrsJSON.String), &inv.Attrs); err != nil {
			return schema.Inventory{}, false, fmt.Errorf("unmarshaling inventory attrs: %w", err)
		}
		// A row stored before the header was filtered keeps only what is
		// served today (ADR-0034: one "degraded" key).
		if inv.Attrs = inv.StoredHeader(); len(inv.Attrs) == 0 {
			inv.Attrs = nil
		}
	}
	return inv, true, nil
}
