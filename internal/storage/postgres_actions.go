package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/bitacora-dev/bitacora/internal/actionconfirm"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

var _ actionconfirm.Backend = (*PostgresStore)(nil)

func (s *PostgresStore) StoreActionToken(ctx context.Context, t actionconfirm.TokenRecord) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO action_tokens(id,request_id,token_hash,subject,host_id,operation,expires_at,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, t.ID, t.RequestID, t.TokenHash, t.Subject, t.HostID, int32(t.Operation), t.ExpiresAt.UnixMilli(), t.CreatedAt.UnixMilli())
	return err
}
func (s *PostgresStore) FindActionTokens(ctx context.Context, id string) ([]actionconfirm.TokenRecord, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,request_id,token_hash,subject,host_id,operation,expires_at,used_at,created_at FROM action_tokens WHERE request_id=$1`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []actionconfirm.TokenRecord
	for rows.Next() {
		var t actionconfirm.TokenRecord
		var op int32
		var expires, created int64
		var used sql.NullInt64
		if err := rows.Scan(&t.ID, &t.RequestID, &t.TokenHash, &t.Subject, &t.HostID, &op, &expires, &used, &created); err != nil {
			return nil, err
		}
		t.Operation = bitacorapb.PackageOperation(op)
		t.ExpiresAt = time.UnixMilli(expires).UTC()
		t.CreatedAt = time.UnixMilli(created).UTC()
		if used.Valid {
			at := time.UnixMilli(used.Int64).UTC()
			t.UsedAt = &at
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
func (s *PostgresStore) ConsumeActionToken(ctx context.Context, id string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE action_tokens SET used_at=$1 WHERE id=$2 AND used_at IS NULL`, at.UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
func (s *PostgresStore) AppendActionAudit(ctx context.Context, e actionconfirm.AuditEvent) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO action_audit_events(id,request_id,subject,host_id,operation,network_origin,result,occurred_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)`, e.ID, e.RequestID, e.Subject, e.HostID, int32(e.Operation), e.NetworkOrigin, string(e.Result), e.OccurredAt.UnixMilli())
	return err
}
func (s *PostgresStore) QueuePendingOrder(ctx context.Context, o actionconfirm.PendingOrder) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, fmt.Sprintf("package-order:%s:%d", o.HostID, o.Operation)); err != nil {
		return err
	}
	var exists bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pending_package_operations p LEFT JOIN package_operation_claims c ON c.request_id=p.request_id LEFT JOIN jobs j ON j.id=p.request_id AND j.host_id=p.host_id WHERE p.host_id=$1 AND p.operation=$2 AND (p.expires_at>$3 OR c.request_id IS NOT NULL) AND (j.id IS NULL OR j.status='running'))`, o.HostID, int32(o.Operation), o.CreatedAt.UnixMilli()).Scan(&exists)
	if err != nil {
		return err
	}
	if exists {
		return actionconfirm.ErrOrderInProgress
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO pending_package_operations(request_id,host_id,operation,expires_at,created_at) VALUES($1,$2,$3,$4,$5)`, o.RequestID, o.HostID, int32(o.Operation), o.ExpiresAt.UnixMilli(), o.CreatedAt.UnixMilli())
	if err != nil {
		return err
	}
	return tx.Commit()
}
func (s *PostgresStore) NextPendingOrder(ctx context.Context, host string, now time.Time) *bitacorapb.PendingPackageOperation {
	var id string
	var op int32
	var expires int64
	err := s.db.QueryRowContext(ctx, `SELECT request_id,operation,expires_at FROM pending_package_operations WHERE host_id=$1 AND expires_at>$2 AND NOT EXISTS (SELECT 1 FROM package_operation_claims c WHERE c.request_id=pending_package_operations.request_id) ORDER BY created_at ASC LIMIT 1`, host, now.UnixMilli()).Scan(&id, &op, &expires)
	if err != nil {
		return nil
	}
	return &bitacorapb.PendingPackageOperation{RequestId: id, Operation: bitacorapb.PackageOperation(op), ExpiresAtMs: expires}
}
func (s *PostgresStore) ClaimPendingOrder(ctx context.Context, host, id string, now time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO package_operation_claims(request_id,host_id,claimed_at) SELECT request_id,host_id,$1 FROM pending_package_operations WHERE host_id=$2 AND request_id=$3 AND expires_at>$4 ON CONFLICT(request_id) DO NOTHING`, now.UnixMilli(), host, id, now.UnixMilli())
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil || n == 1 {
		return n == 1, err
	}
	var existing string
	err = s.db.QueryRowContext(ctx, `SELECT host_id FROM package_operation_claims WHERE request_id=$1`, id).Scan(&existing)
	if err == sql.ErrNoRows {
		return false, nil
	}
	return existing == host, err
}
func (s *PostgresStore) PackageOrderStatus(ctx context.Context, host, id string, now time.Time) (actionconfirm.OrderStatus, error) {
	var created, expires int64
	var picked sql.NullInt64
	err := s.db.QueryRowContext(ctx, `SELECT p.created_at,p.expires_at,c.claimed_at FROM pending_package_operations p LEFT JOIN package_operation_claims c ON c.request_id=p.request_id WHERE p.host_id=$1 AND p.request_id=$2`, host, id).Scan(&created, &expires, &picked)
	if err == sql.ErrNoRows {
		return actionconfirm.OrderStatus{}, actionconfirm.ErrOrderNotFound
	}
	if err != nil {
		return actionconfirm.OrderStatus{}, err
	}
	out := actionconfirm.OrderStatus{State: "queued", CreatedAt: time.UnixMilli(created).UTC(), ExpiresAt: time.UnixMilli(expires).UTC()}
	if picked.Valid {
		at := time.UnixMilli(picked.Int64).UTC()
		out.PickedAt = &at
		out.State = "picked"
	} else if !now.Before(out.ExpiresAt) {
		out.State = "expired"
	}
	return out, nil
}
