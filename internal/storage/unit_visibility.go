package storage

import (
	"context"
	"database/sql"
)

func readUnitVisibility(ctx context.Context, db *sql.DB, query, host string) (map[string]bool, error) {
	rows, err := db.QueryContext(ctx, query, host)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var unit string
		var visible bool
		if err := rows.Scan(&unit, &visible); err != nil {
			return nil, err
		}
		out[unit] = visible
	}
	return out, rows.Err()
}
func (s *SQLiteStore) UnitVisibility(ctx context.Context, host string) (map[string]bool, error) {
	db, err := s.inventoryDB()
	if err != nil {
		return nil, err
	}
	return readUnitVisibility(ctx, db, `SELECT unit, visible FROM unit_visibility WHERE host_id = ?`, host)
}
func (s *SQLiteStore) SetUnitVisibility(ctx context.Context, host, unit string, visible bool) error {
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.inventoryDB()
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `INSERT INTO unit_visibility (host_id,unit,visible) VALUES (?,?,?) ON CONFLICT(host_id,unit) DO UPDATE SET visible=excluded.visible`, host, unit, visible)
		return err
	})
}
func (s *SQLiteStore) ClearUnitVisibility(ctx context.Context, host, unit string) error {
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.inventoryDB()
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `DELETE FROM unit_visibility WHERE host_id=? AND unit=?`, host, unit)
		return err
	})
}
func (s *PostgresStore) UnitVisibility(ctx context.Context, host string) (map[string]bool, error) {
	return readUnitVisibility(ctx, s.db, `SELECT unit,visible FROM unit_visibility WHERE host_id=$1`, host)
}
func (s *PostgresStore) SetUnitVisibility(ctx context.Context, host, unit string, visible bool) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO unit_visibility (host_id,unit,visible) VALUES ($1,$2,$3) ON CONFLICT(host_id,unit) DO UPDATE SET visible=excluded.visible`, host, unit, visible)
	return err
}
func (s *PostgresStore) ClearUnitVisibility(ctx context.Context, host, unit string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM unit_visibility WHERE host_id=$1 AND unit=$2`, host, unit)
	return err
}
