package storage

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// FleetInventories returns the latest inventory snapshots in one query.
func (s *SQLiteStore) FleetInventories(ctx context.Context) ([]schema.Inventory, error) {
	db, err := s.inventoryDB()
	if err != nil {
		return nil, err
	}
	return fleetInventories(ctx, db)
}

// FleetInventories returns the latest inventory snapshots in one query.
func (s *PostgresStore) FleetInventories(ctx context.Context) ([]schema.Inventory, error) {
	return fleetInventories(ctx, s.db)
}

func fleetInventories(ctx context.Context, db *sql.DB) ([]schema.Inventory, error) {
	rows, err := db.QueryContext(ctx, `SELECT host_id, kind, reported_at, schema, items_json FROM inventories WHERE kind IN ('hardware_identity','package_update','disk','scheduled_job','systemd_service')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []schema.Inventory
	for rows.Next() {
		inv, _, err := scanInventory(rows)
		if err != nil {
			return nil, err
		}
		result = append(result, inv)
	}
	return result, rows.Err()
}

// FleetLatestJobs returns the most recent run per host and job in one query.
func (s *SQLiteStore) FleetLatestJobs(ctx context.Context) ([]schema.Job, error) {
	db, err := s.jobsDatabase()
	if err != nil {
		return nil, err
	}
	return fleetLatestJobs(ctx, db)
}

// FleetLatestJobs returns the most recent run per host and job in one query.
func (s *PostgresStore) FleetLatestJobs(ctx context.Context) ([]schema.Job, error) {
	return fleetLatestJobs(ctx, s.db)
}

func fleetLatestJobs(ctx context.Context, db *sql.DB) ([]schema.Job, error) {
	rows, err := db.QueryContext(ctx, `SELECT id,job_name,host_id,started_at,finished_at,duration_seconds,status,exit_code,signal,stats_json,peer_host_id,trigger,next_expected,log_refs_json,schema FROM (SELECT *, row_number() OVER (PARTITION BY host_id, job_name ORDER BY started_at DESC, id DESC) AS rn FROM jobs) ranked WHERE rn = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectJobs(rows)
}

// FleetEventCounts counts recent warning and critical events without loading
// their bodies into memory. A missing map key represents a count of zero.
func (s *PostgresStore) FleetEventCounts(ctx context.Context, from, to time.Time) (map[string]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT host_id, COUNT(*) FROM events WHERE ts BETWEEN $1 AND $2 AND severity IN ('warn','critical') GROUP BY host_id`, from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return fleetCounts(rows)
}

// FleetEventCounts performs one grouped query over the relevant SQLite shards.
func (s *SQLiteStore) FleetEventCounts(ctx context.Context, from, to time.Time) (map[string]int, error) {
	months := monthsBetween(from, to)
	if len(months) == 0 {
		return map[string]int{}, nil
	}
	for _, month := range months {
		if _, err := s.monthDB(month); err != nil {
			return nil, err
		}
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	parts := make([]string, 0, len(months))
	for i, month := range months {
		alias := fmt.Sprintf("m%d", i)
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("ATTACH DATABASE ? AS %s", alias), s.pathForMonth(month)); err != nil {
			return nil, err
		}
		parts = append(parts, fmt.Sprintf("SELECT host_id,ts,severity FROM %s.events", alias))
	}
	query := fmt.Sprintf("SELECT host_id, COUNT(*) FROM (%s) WHERE ts BETWEEN ? AND ? AND severity IN ('warn','critical') GROUP BY host_id", strings.Join(parts, " UNION ALL "))
	rows, err := conn.QueryContext(ctx, query, from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return fleetCounts(rows)
}

func fleetCounts(rows *sql.Rows) (map[string]int, error) {
	counts := map[string]int{}
	for rows.Next() {
		var id string
		var count int
		if err := rows.Scan(&id, &count); err != nil {
			return nil, err
		}
		counts[id] = count
	}
	return counts, rows.Err()
}
