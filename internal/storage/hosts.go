package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/bitacora-dev/bitacora/internal/actionconfirm"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

// hostColumns are added to a hosts table created before them.
// capabilities_json is the capability object of the latest manifest
// (ADR-0004), kept for ADR-0033 section 5.
var hostColumns = []sqliteColumn{
	{table: "hosts", name: "capabilities_json", decl: "TEXT"},
}

func scanHostCapabilities(row *sql.Row, hostID string) ([]byte, bool, error) {
	var raw sql.NullString
	if err := row.Scan(&raw); err != nil {
		if err == sql.ErrNoRows {
			return nil, false, nil
		}
		return nil, false, fmt.Errorf("reading capabilities of host %s: %w", hostID, err)
	}
	if !raw.Valid || raw.String == "" {
		return nil, false, nil
	}
	return []byte(raw.String), true, nil
}

var hostMigrations = []string{
	`CREATE TABLE IF NOT EXISTS hosts (
		id            TEXT PRIMARY KEY,
		name          TEXT NOT NULL DEFAULT '',
		hostname      TEXT NOT NULL DEFAULT '',
		agent_version TEXT NOT NULL DEFAULT '',
		last_seen_at  INTEGER
	)`,
	// Action tokens deliberately live apart from browser sessions, device
	// tokens and ingest tokens. Their hash is bound to exactly one human,
	// host, operation and request, and the used_at transition is durable.
	`CREATE TABLE IF NOT EXISTS action_tokens (
		id          TEXT PRIMARY KEY,
		request_id  TEXT NOT NULL UNIQUE,
		token_hash  TEXT NOT NULL,
		subject     TEXT NOT NULL,
		host_id     TEXT NOT NULL,
		operation   INTEGER NOT NULL,
		expires_at  INTEGER NOT NULL,
		used_at     INTEGER,
		created_at  INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS action_audit_events (
		id             TEXT PRIMARY KEY,
		request_id     TEXT NOT NULL,
		subject        TEXT NOT NULL,
		host_id        TEXT NOT NULL,
		operation      INTEGER NOT NULL,
		network_origin TEXT NOT NULL,
		result         TEXT NOT NULL,
		occurred_at    INTEGER NOT NULL
	)`,
	// Enforce audit immutability in the database as well as at the API
	// boundary. No update/delete API exists, and direct mutation is rejected.
	`CREATE TRIGGER IF NOT EXISTS action_audit_events_no_update
		BEFORE UPDATE ON action_audit_events
		BEGIN SELECT RAISE(ABORT, 'action audit is append-only'); END`,
	`CREATE TRIGGER IF NOT EXISTS action_audit_events_no_delete
		BEFORE DELETE ON action_audit_events
		BEGIN SELECT RAISE(ABORT, 'action audit is append-only'); END`,
	`CREATE TABLE IF NOT EXISTS pending_package_operations (
		request_id TEXT PRIMARY KEY,
		host_id    TEXT NOT NULL,
		operation  INTEGER NOT NULL,
		expires_at INTEGER NOT NULL,
		created_at INTEGER NOT NULL
	)`,
	`CREATE TABLE IF NOT EXISTS package_operation_claims (
        request_id TEXT PRIMARY KEY,
        host_id TEXT NOT NULL,
        claimed_at INTEGER NOT NULL
    )`,
	`CREATE INDEX IF NOT EXISTS idx_pending_package_operations_host_expiry ON pending_package_operations(host_id, expires_at, created_at)`,
}

func scanHosts(rows *sql.Rows) ([]schema.Host, error) {
	defer rows.Close()
	var hosts []schema.Host
	for rows.Next() {
		var host schema.Host
		var lastSeenAt sql.NullInt64
		if err := rows.Scan(&host.ID, &host.Name, &host.Hostname, &host.AgentVersion, &lastSeenAt); err != nil {
			return nil, fmt.Errorf("scanning host: %w", err)
		}
		if lastSeenAt.Valid {
			host.LastSeenAt = time.UnixMilli(lastSeenAt.Int64).UTC()
		}
		hosts = append(hosts, host)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating hosts: %w", err)
	}
	return hosts, nil
}

var _ actionconfirm.Backend = (*SQLiteStore)(nil)

// StoreActionToken persists only the Argon2id hash of a second-factor action
// token. It is intentionally unrelated to the other token tables.
func (s *SQLiteStore) StoreActionToken(ctx context.Context, token actionconfirm.TokenRecord) error {
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.hostDatabase()
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `
			INSERT INTO action_tokens (id, request_id, token_hash, subject, host_id, operation, expires_at, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, token.ID, token.RequestID, token.TokenHash, token.Subject, token.HostID, int32(token.Operation), token.ExpiresAt.UnixMilli(), token.CreatedAt.UnixMilli())
		if err != nil {
			return fmt.Errorf("storing action token: %w", err)
		}
		return nil
	})
}

func (s *SQLiteStore) FindActionTokens(ctx context.Context, requestID string) ([]actionconfirm.TokenRecord, error) {
	db, err := s.hostDatabase()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `
		SELECT id, request_id, token_hash, subject, host_id, operation, expires_at, used_at, created_at
		FROM action_tokens WHERE request_id = ?
	`, requestID)
	if err != nil {
		return nil, fmt.Errorf("querying action tokens: %w", err)
	}
	defer rows.Close()
	var records []actionconfirm.TokenRecord
	for rows.Next() {
		var record actionconfirm.TokenRecord
		var operation int32
		var expiresAt, createdAt int64
		var usedAt sql.NullInt64
		if err := rows.Scan(&record.ID, &record.RequestID, &record.TokenHash, &record.Subject, &record.HostID, &operation, &expiresAt, &usedAt, &createdAt); err != nil {
			return nil, fmt.Errorf("scanning action token: %w", err)
		}
		record.Operation = bitacorapb.PackageOperation(operation)
		record.ExpiresAt = time.UnixMilli(expiresAt).UTC()
		record.CreatedAt = time.UnixMilli(createdAt).UTC()
		if usedAt.Valid {
			at := time.UnixMilli(usedAt.Int64).UTC()
			record.UsedAt = &at
		}
		records = append(records, record)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating action tokens: %w", err)
	}
	return records, nil
}

func (s *SQLiteStore) ConsumeActionToken(ctx context.Context, tokenID string, usedAt time.Time) (bool, error) {
	var consumed bool
	err := s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.hostDatabase()
		if err != nil {
			return err
		}
		result, err := db.ExecContext(ctx, `UPDATE action_tokens SET used_at = ? WHERE id = ? AND used_at IS NULL`, usedAt.UnixMilli(), tokenID)
		if err != nil {
			return fmt.Errorf("consuming action token: %w", err)
		}
		count, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("checking consumed action token: %w", err)
		}
		consumed = count == 1
		return nil
	})
	return consumed, err
}

// AppendActionAudit is the only audit write. There is deliberately no matching
// update or delete method, and migrations add triggers as a second barrier.
func (s *SQLiteStore) AppendActionAudit(ctx context.Context, event actionconfirm.AuditEvent) error {
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.hostDatabase()
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `
			INSERT INTO action_audit_events (id, request_id, subject, host_id, operation, network_origin, result, occurred_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`, event.ID, event.RequestID, event.Subject, event.HostID, int32(event.Operation), event.NetworkOrigin, string(event.Result), event.OccurredAt.UnixMilli())
		if err != nil {
			return fmt.Errorf("appending action audit event: %w", err)
		}
		return nil
	})
}

func (s *SQLiteStore) QueuePendingOrder(ctx context.Context, order actionconfirm.PendingOrder) error {
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.hostDatabase()
		if err != nil {
			return err
		}
		rows, err := db.QueryContext(ctx, `SELECT p.request_id, c.request_id IS NOT NULL FROM pending_package_operations p LEFT JOIN package_operation_claims c ON c.request_id=p.request_id WHERE p.host_id=? AND p.operation=? AND (p.expires_at>? OR c.request_id IS NOT NULL)`, order.HostID, int32(order.Operation), order.CreatedAt.UnixMilli())
		if err != nil {
			return err
		}
		type prior struct {
			id      string
			claimed bool
		}
		var existing []prior
		for rows.Next() {
			var p prior
			if err := rows.Scan(&p.id, &p.claimed); err != nil {
				rows.Close()
				return err
			}
			existing = append(existing, p)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()
		jobs, err := s.jobsDatabase()
		if err != nil {
			return err
		}
		for _, p := range existing {
			var status string
			err := jobs.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id=? AND host_id=?`, p.id, order.HostID).Scan(&status)
			if err != nil && err != sql.ErrNoRows {
				return err
			}
			if err == sql.ErrNoRows || status == "running" {
				return actionconfirm.ErrOrderInProgress
			}
		}
		_, err = db.ExecContext(ctx, `
			INSERT INTO pending_package_operations (request_id, host_id, operation, expires_at, created_at)
			VALUES (?, ?, ?, ?, ?)
		`, order.RequestID, order.HostID, int32(order.Operation), order.ExpiresAt.UnixMilli(), order.CreatedAt.UnixMilli())
		if err != nil {
			return fmt.Errorf("queueing pending package operation: %w", err)
		}
		return nil
	})
}

// NextPendingOrder is deliberately a pull-only transport.PendingOrderSource:
// the hub never opens a command channel to an agent and only returns the
// closed protobuf operation after it was human-confirmed.
func (s *SQLiteStore) NextPendingOrder(ctx context.Context, hostID string, now time.Time) *bitacorapb.PendingPackageOperation {
	db, err := s.hostDatabase()
	if err != nil {
		return nil
	}
	var requestID string
	var operation int32
	var expiresAt int64
	err = db.QueryRowContext(ctx, `
		SELECT request_id, operation, expires_at
		FROM pending_package_operations
		WHERE host_id = ? AND expires_at > ? AND NOT EXISTS (SELECT 1 FROM package_operation_claims c WHERE c.request_id = pending_package_operations.request_id)
		ORDER BY created_at ASC LIMIT 1
	`, hostID, now.UnixMilli()).Scan(&requestID, &operation, &expiresAt)
	if err != nil {
		return nil
	}
	return &bitacorapb.PendingPackageOperation{
		RequestId: requestID, Operation: bitacorapb.PackageOperation(operation), ExpiresAtMs: expiresAt,
	}
}

func (s *SQLiteStore) ClaimPendingOrder(ctx context.Context, hostID, requestID string, now time.Time) (bool, error) {
	var claimed bool
	err := s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.hostDatabase()
		if err != nil {
			return err
		}
		result, err := db.ExecContext(ctx, `INSERT INTO package_operation_claims(request_id,host_id,claimed_at) SELECT request_id,host_id,? FROM pending_package_operations WHERE host_id=? AND request_id=? AND expires_at>? ON CONFLICT(request_id) DO NOTHING`, now.UnixMilli(), hostID, requestID, now.UnixMilli())
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		claimed = count == 1
		if !claimed {
			var existing string
			err := db.QueryRowContext(ctx, `SELECT host_id FROM package_operation_claims WHERE request_id=?`, requestID).Scan(&existing)
			if err == nil {
				claimed = existing == hostID
			} else if err != sql.ErrNoRows {
				return err
			}
		}
		return nil
	})
	return claimed, err
}

func (s *SQLiteStore) PackageOrderStatus(ctx context.Context, hostID, requestID string, now time.Time) (actionconfirm.OrderStatus, error) {
	db, err := s.hostDatabase()
	if err != nil {
		return actionconfirm.OrderStatus{}, err
	}
	var created, expires int64
	var picked sql.NullInt64
	err = db.QueryRowContext(ctx, `SELECT p.created_at,p.expires_at,c.claimed_at FROM pending_package_operations p LEFT JOIN package_operation_claims c ON c.request_id=p.request_id WHERE p.host_id=? AND p.request_id=?`, hostID, requestID).Scan(&created, &expires, &picked)
	if err == sql.ErrNoRows {
		return actionconfirm.OrderStatus{}, actionconfirm.ErrOrderNotFound
	}
	if err != nil {
		return actionconfirm.OrderStatus{}, err
	}
	result := actionconfirm.OrderStatus{State: "queued", CreatedAt: time.UnixMilli(created).UTC(), ExpiresAt: time.UnixMilli(expires).UTC()}
	if picked.Valid {
		at := time.UnixMilli(picked.Int64).UTC()
		result.PickedAt = &at
		result.State = "picked"
	} else if !now.Before(result.ExpiresAt) {
		result.State = "expired"
	}
	return result, nil
}
