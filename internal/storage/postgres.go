package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// postgresMigrations creates the events table with the PostgreSQL-native
// indexing ADR-0003 calls for: BRIN over the (naturally time-ordered)
// timestamp column, GIN over the JSONB attrs for the flexible-attribute
// case, and a GIN full-text index over title as the FTS5 equivalent.
//
// Unlike SQLite, there's no monthly-file partitioning here yet — this
// implementation is scoped to matching SQLite's Relational behavior
// (this task's acceptance criterion), not native table partitioning,
// which ADR-0003 mentions but doesn't require for this task. Flagged as
// a followup.
var postgresMigrations = []string{
	`CREATE TABLE IF NOT EXISTS action_tokens (id TEXT PRIMARY KEY,request_id TEXT NOT NULL UNIQUE,token_hash TEXT NOT NULL,subject TEXT NOT NULL,host_id TEXT NOT NULL,operation INTEGER NOT NULL,expires_at BIGINT NOT NULL,used_at BIGINT,created_at BIGINT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS action_audit_events (id TEXT PRIMARY KEY,request_id TEXT NOT NULL,subject TEXT NOT NULL,host_id TEXT NOT NULL,operation INTEGER NOT NULL,network_origin TEXT NOT NULL,result TEXT NOT NULL,occurred_at BIGINT NOT NULL)`,
	`CREATE OR REPLACE FUNCTION reject_action_audit_mutation() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'action audit is append-only'; END $$`,
	`DO $$ BEGIN IF NOT EXISTS (SELECT 1 FROM pg_trigger WHERE tgname='action_audit_immutable' AND tgrelid='action_audit_events'::regclass) THEN CREATE TRIGGER action_audit_immutable BEFORE UPDATE OR DELETE ON action_audit_events FOR EACH ROW EXECUTE FUNCTION reject_action_audit_mutation(); END IF; END $$`,
	`CREATE TABLE IF NOT EXISTS pending_package_operations (request_id TEXT PRIMARY KEY,host_id TEXT NOT NULL,operation INTEGER NOT NULL,expires_at BIGINT NOT NULL,created_at BIGINT NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS idx_pending_package_operations_host_expiry ON pending_package_operations(host_id,expires_at,created_at)`,
	`CREATE TABLE IF NOT EXISTS package_operation_claims (request_id TEXT PRIMARY KEY,host_id TEXT NOT NULL,claimed_at BIGINT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS unit_visibility (host_id TEXT NOT NULL, unit TEXT NOT NULL, visible BOOLEAN NOT NULL, PRIMARY KEY (host_id, unit))`,
	`CREATE TABLE IF NOT EXISTS events (
		id            TEXT PRIMARY KEY,
		ts            BIGINT NOT NULL,
		ts_received   BIGINT,
		host_id       TEXT NOT NULL,
		source        TEXT NOT NULL,
		type          TEXT NOT NULL,
		severity      TEXT NOT NULL,
		title         TEXT NOT NULL,
		subject_json  JSONB,
		attrs_json    JSONB,
		fingerprint   TEXT,
		log_refs_json JSONB,
		schema        INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_events_ts_brin ON events USING BRIN (ts)`,
	`CREATE INDEX IF NOT EXISTS idx_events_host_ts ON events (host_id, ts)`,
	`CREATE INDEX IF NOT EXISTS idx_events_attrs_gin ON events USING GIN (attrs_json)`,
	`CREATE INDEX IF NOT EXISTS idx_events_title_fts ON events USING GIN (to_tsvector('english', title))`,
	// inventories has no time dimension worth indexing: it's a latest-only
	// snapshot per (host_id, kind), replaced in place (ADR-0015).
	`CREATE TABLE IF NOT EXISTS inventories (
		host_id     TEXT NOT NULL,
		kind        TEXT NOT NULL,
		reported_at BIGINT NOT NULL,
		schema      INTEGER NOT NULL,
		items_json  JSONB NOT NULL,
		attrs_json  JSONB,
		window_end  BIGINT,
		PRIMARY KEY (host_id, kind)
	)`,
	`CREATE TABLE IF NOT EXISTS hosts (
		id            TEXT PRIMARY KEY,
		name          TEXT NOT NULL DEFAULT '',
		hostname      TEXT NOT NULL DEFAULT '',
		agent_version TEXT NOT NULL DEFAULT '',
		last_seen_at  BIGINT
	)`,
	`CREATE TABLE IF NOT EXISTS jobs (id TEXT PRIMARY KEY, job_name TEXT NOT NULL, host_id TEXT NOT NULL, started_at BIGINT NOT NULL, finished_at BIGINT, duration_seconds DOUBLE PRECISION, status TEXT NOT NULL, exit_code INTEGER, signal TEXT, stats_json JSONB, peer_host_id TEXT, trigger TEXT, next_expected BIGINT, log_refs_json JSONB, schema INTEGER NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_host_finished ON jobs (host_id, finished_at)`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_host_status_started ON jobs (host_id, status, started_at DESC)`,
	`CREATE TABLE IF NOT EXISTS job_output (job_id TEXT NOT NULL REFERENCES jobs(id), sequence BIGINT NOT NULL, ts BIGINT NOT NULL, stream TEXT NOT NULL, message TEXT NOT NULL, PRIMARY KEY (job_id, sequence))`,
}

// PostgresStore is the optional Relational backend (ADR-0003): same
// interface and behavior as SQLiteStore, kept green in CI alongside it
// from day one, per that ADR's explicit "no es un plan para después"
// requirement.
//
// Unlike SQLite, PostgreSQL handles concurrent writers natively — there's
// no single-writer-goroutine queue here, because that serialization in
// SQLiteStore exists specifically to work around SQLite's single-writer
// lock, a problem PostgreSQL doesn't have.
type PostgresStore struct {
	db *sql.DB
}

var _ Relational = (*PostgresStore)(nil)

// NewPostgresStore opens a connection pool to dsn (a standard PostgreSQL
// connection string, e.g. "postgres://user@host:port/dbname?sslmode=disable")
// and runs migrations.
func NewPostgresStore(dsn string) (*PostgresStore, error) {
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening postgres: %w", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("pinging postgres: %w", err)
	}

	for _, stmt := range postgresMigrations {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrating postgres: %w", err)
		}
	}
	for _, stmt := range []string{
		`ALTER TABLE jobs ALTER COLUMN finished_at DROP NOT NULL`,
		`ALTER TABLE jobs ALTER COLUMN duration_seconds DROP NOT NULL`,
		`ALTER TABLE jobs ALTER COLUMN exit_code DROP NOT NULL`,
		`ALTER TABLE jobs ADD COLUMN IF NOT EXISTS peer_host_id TEXT`,
		`ALTER TABLE jobs ADD COLUMN IF NOT EXISTS trigger TEXT`,
		`ALTER TABLE jobs ADD COLUMN IF NOT EXISTS next_expected BIGINT`,
		`ALTER TABLE jobs ADD COLUMN IF NOT EXISTS log_refs_json JSONB`,
		// ADR-0033: the inventory header, the end of a measurement
		// inventory's window, and the host's latest capability object.
		`ALTER TABLE inventories ADD COLUMN IF NOT EXISTS attrs_json JSONB`,
		`ALTER TABLE inventories ADD COLUMN IF NOT EXISTS window_end BIGINT`,
		`ALTER TABLE hosts ADD COLUMN IF NOT EXISTS capabilities_json JSONB`,
		`ALTER TABLE jobs ADD COLUMN IF NOT EXISTS finished_at_approximate BOOLEAN NOT NULL DEFAULT FALSE`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrating postgres jobs: %w", err)
		}
	}

	return &PostgresStore{db: db}, nil
}

// Close implements Relational.
func (s *PostgresStore) Close() error { return s.db.Close() }

// InsertEvent implements Relational.
func (s *PostgresStore) InsertEvent(ctx context.Context, e schema.Event) error {
	if err := e.Validate(); err != nil {
		return fmt.Errorf("invalid event: %w", err)
	}

	subjectJSON, err := json.Marshal(e.Subject)
	if err != nil {
		return fmt.Errorf("marshaling subject: %w", err)
	}
	attrsJSON, err := json.Marshal(e.Attrs)
	if err != nil {
		return fmt.Errorf("marshaling attrs: %w", err)
	}
	logRefsJSON, err := json.Marshal(e.LogRefs)
	if err != nil {
		return fmt.Errorf("marshaling log_refs: %w", err)
	}

	var tsReceived any
	if !e.TSReceived.IsZero() {
		tsReceived = e.TSReceived.UnixMilli()
	}

	_, err = s.db.ExecContext(ctx, `
		INSERT INTO events (id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (id) DO NOTHING
	`, e.ID, e.TS.UnixMilli(), tsReceived, e.HostID, e.Source, e.Type, string(e.Severity), e.Title,
		string(subjectJSON), string(attrsJSON), e.Fingerprint, string(logRefsJSON), e.Schema)
	if err != nil {
		return fmt.Errorf("inserting event %s: %w", e.ID, err)
	}
	return nil
}

// ListEvents implements Relational.
func (s *PostgresStore) ListEvents(ctx context.Context, from, to time.Time, hostID string) ([]schema.Event, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema
		FROM events
		WHERE ts BETWEEN $1 AND $2 AND ($3 = '' OR host_id = $3)
		ORDER BY ts ASC
	`, from.UnixMilli(), to.UnixMilli(), hostID)
	if err != nil {
		return nil, fmt.Errorf("querying events: %w", err)
	}
	defer rows.Close()

	return scanEvents(rows)
}

// ListLatestEvents implements Relational. PostgreSQL keeps every event in
// one table, so "the newest limit rows, whenever they happened" is the
// query it already has an ordering for.
func (s *PostgresStore) ListLatestEvents(ctx context.Context, hostID string, limit int) ([]schema.Event, error) {
	if limit <= 0 {
		return []schema.Event{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema
		FROM events
		WHERE ($1 = '' OR host_id = $1)
		ORDER BY ts DESC, id DESC
		LIMIT $2
	`, hostID, limit)
	if err != nil {
		return nil, fmt.Errorf("querying latest events: %w", err)
	}
	defer rows.Close()

	return scanEvents(rows)
}

// ListEventPage implements Relational with database-side filtering and
// pagination for the event-history API.
func (s *PostgresStore) ListEventPage(ctx context.Context, from, to time.Time, hostID, severity, eventType string, limit, offset int) ([]schema.Event, int, error) {
	limit, offset, err := checkEventPage(from, to, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	var total int
	err = s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM events
		WHERE ts BETWEEN $1 AND $2
			AND ($3 = '' OR host_id = $3)
			AND ($4 = '' OR severity = $4)
			AND ($5 = '' OR type = $5)
	`, from.UnixMilli(), to.UnixMilli(), hostID, severity, eventType).Scan(&total)
	if err != nil {
		return nil, 0, fmt.Errorf("counting events: %w", err)
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema
		FROM events
		WHERE ts BETWEEN $1 AND $2
			AND ($3 = '' OR host_id = $3)
			AND ($4 = '' OR severity = $4)
			AND ($5 = '' OR type = $5)
		ORDER BY ts DESC, id DESC
		LIMIT $6 OFFSET $7
	`, from.UnixMilli(), to.UnixMilli(), hostID, severity, eventType, limit, offset)
	if err != nil {
		return nil, 0, fmt.Errorf("querying event page: %w", err)
	}
	defer rows.Close()

	events, err := scanEvents(rows)
	if err != nil {
		return nil, 0, err
	}
	return events, total, nil
}

// SearchEventTitles implements Relational using PostgreSQL full-text
// search (the GIN index in postgresMigrations) — the equivalent of
// SQLite's FTS5 for this backend.
func (s *PostgresStore) SearchEventTitles(ctx context.Context, query string, limit int) ([]schema.Event, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema
		FROM events
		WHERE to_tsvector('english', title) @@ plainto_tsquery('english', $1)
		ORDER BY ts DESC
		LIMIT $2
	`, query, limit)
	if err != nil {
		return nil, fmt.Errorf("searching events: %w", err)
	}
	defer rows.Close()

	return scanEvents(rows)
}

// UpsertInventory implements Relational.
func (s *PostgresStore) UpsertInventory(ctx context.Context, inv schema.Inventory) error {
	_, err := s.UpsertInventoryWithResult(ctx, inv)
	return err
}

// UpsertInventoryWithResult reports a significant discarded older measurement.
func (s *PostgresStore) UpsertInventoryWithResult(ctx context.Context, inv schema.Inventory) (bool, error) {
	if err := inv.Validate(); err != nil {
		return false, fmt.Errorf("invalid inventory: %w", err)
	}

	row, err := newInventoryRow(inv)
	if err != nil {
		return false, err
	}

	// Keep the row lock from the upsert until the diagnostic comparison so
	// a concurrent update cannot change the margin we report.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO inventories (host_id, kind, reported_at, schema, items_json, attrs_json, window_end)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (host_id, kind) DO UPDATE SET
			reported_at = excluded.reported_at,
			schema = excluded.schema,
			items_json = excluded.items_json,
			attrs_json = excluded.attrs_json,
			window_end = excluded.window_end
		`+inventoryUpsertGuard(`$8`),
		inv.HostID, string(inv.Kind), inv.ReportedAt.UnixMilli(), inv.Schema, row.items, row.attrs, row.windowEnd, inventoryGuardHorizon(time.Now()))
	if err != nil {
		return false, fmt.Errorf("upserting inventory %s/%s: %w", inv.HostID, inv.Kind, err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	if n == 0 && row.windowEnd.Valid {
		var stored int64
		if err := tx.QueryRowContext(ctx, `SELECT window_end FROM inventories WHERE host_id = $1 AND kind = $2`, inv.HostID, string(inv.Kind)).Scan(&stored); err != nil {
			return false, err
		}
		ignored := stored-row.windowEnd.Int64 > measurementReorderMargin.Milliseconds()
		return ignored, tx.Commit()
	}
	return false, tx.Commit()
}

// GetInventory implements Relational.
func (s *PostgresStore) GetInventory(ctx context.Context, hostID string, kind schema.InventoryKind) (schema.Inventory, bool, error) {
	row := s.db.QueryRowContext(ctx, inventorySelect+` WHERE host_id = $1 AND kind = $2`, hostID, string(kind))
	return scanInventory(row)
}

// CreateHost implements Relational.
func (s *PostgresStore) CreateHost(ctx context.Context, hostID, name string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO hosts (id, name) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET name = excluded.name`, hostID, name)
	if err != nil {
		return fmt.Errorf("creating host %s: %w", hostID, err)
	}
	return nil
}

// HostExists implements Relational.
func (s *PostgresStore) HostExists(ctx context.Context, hostID string) (bool, error) {
	var exists bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM hosts WHERE id = $1)`, hostID).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking host %s: %w", hostID, err)
	}
	return exists, nil
}

// RecordHostManifest implements Relational.
func (s *PostgresStore) RecordHostManifest(ctx context.Context, hostID, hostname, agentVersion string, receivedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO hosts (id, hostname, agent_version, last_seen_at) VALUES ($1, $2, $3, $4) ON CONFLICT (id) DO UPDATE SET hostname = excluded.hostname, agent_version = excluded.agent_version, last_seen_at = excluded.last_seen_at`, hostID, hostname, agentVersion, receivedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("recording manifest for host %s: %w", hostID, err)
	}
	return nil
}

// RecordHostCapabilities implements Relational.
func (s *PostgresStore) RecordHostCapabilities(ctx context.Context, hostID string, capabilities []byte) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO hosts (id, capabilities_json) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET capabilities_json = excluded.capabilities_json`, hostID, string(capabilities))
	if err != nil {
		return fmt.Errorf("recording capabilities for host %s: %w", hostID, err)
	}
	return nil
}

// GetHostCapabilities implements Relational.
func (s *PostgresStore) GetHostCapabilities(ctx context.Context, hostID string) ([]byte, bool, error) {
	return scanHostCapabilities(s.db.QueryRowContext(ctx, `SELECT capabilities_json FROM hosts WHERE id = $1`, hostID), hostID)
}

// RecordHostSeen implements Relational.
func (s *PostgresStore) RecordHostSeen(ctx context.Context, hostID string, receivedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO hosts (id, last_seen_at) VALUES ($1, $2) ON CONFLICT (id) DO UPDATE SET last_seen_at = excluded.last_seen_at`, hostID, receivedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("recording seen host %s: %w", hostID, err)
	}
	return nil
}

// ListHosts implements Relational.
func (s *PostgresStore) ListHosts(ctx context.Context) ([]schema.Host, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, hostname, agent_version, last_seen_at FROM hosts ORDER BY CASE WHEN name = '' THEN hostname ELSE name END, id`)
	if err != nil {
		return nil, fmt.Errorf("listing hosts: %w", err)
	}
	return scanHosts(rows)
}
