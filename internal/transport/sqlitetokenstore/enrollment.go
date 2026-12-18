package sqlitetokenstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/transport"
)

// CreateEnrollmentCode implements transport.EnrollmentStore.
//
// The code is hashed with the same Argon2id parameters as an ingest token,
// and for the same reason: a copy of tokens.db must not contain anything
// that can be presented to the hub. It also means the hub physically cannot
// show a code twice, which is what makes "shown once" a property of the
// design rather than a promise in the UI.
//
// A code in the identified format also stores its lookup id in clear: the id is
// not a secret (it selects a row, it authorizes nothing), and keeping it
// readable is what lets a presented code cost one verification instead of one
// per pending code. The hash covers the whole string, id included. A second
// code with an id already in use is refused with transport.ErrEnrollmentCodeIDTaken
// so the caller can mint another. A code in the legacy format is stored without
// an id; a string that is neither format could never be presented and is
// refused.
func (s *Store) CreateEnrollmentCode(ctx context.Context, plaintextCode string, code transport.EnrollmentCode) error {
	if plaintextCode == "" {
		return errors.New("refusing to store an empty enrollment code")
	}
	if code.ExpiresAt.IsZero() {
		return errors.New("an enrollment code must have an expiry")
	}
	kind, id := transport.ClassifyEnrollmentCode(plaintextCode)
	if kind == transport.EnrollmentCodeMalformed {
		return errors.New("refusing to store an enrollment code in no known format")
	}
	var lookupID any
	if kind == transport.EnrollmentCodeIdentified {
		lookupID = id
	}

	hash, err := transport.HashToken(plaintextCode)
	if err != nil {
		return fmt.Errorf("hashing enrollment code: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO enrollment_codes (code_hash, lookup_id, label, expected_host_id, created_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)
	`, hash, lookupID, code.Label, code.ExpectedHostID, s.clock().UTC().UnixMilli(), code.ExpiresAt.UTC().UnixMilli()); err != nil {
		if lookupID != nil && strings.Contains(err.Error(), "UNIQUE constraint failed") {
			return transport.ErrEnrollmentCodeIDTaken
		}
		return fmt.Errorf("storing enrollment code: %w", err)
	}
	return nil
}

type enrollmentCandidate struct {
	id   int64
	code transport.EnrollmentCode
}

// findEnrollmentCode returns the live code plaintextCode matches, consuming
// nothing. nil with no error means no live code matched.
//
// How much Argon2id work a presented string costs is decided before any hash:
//
//   - not a code in either format: none, and the store is not even queried;
//   - a code with a lookup id: the one live row with that id, so none when there
//     is no such row and exactly one otherwise. A code in this format is never
//     checked against legacy rows;
//   - a legacy-format code: every live row without an id, which exist only for
//     codes issued before lookup ids and stop existing when the last of them
//     expires (ADR-0027). A legacy-format code is never checked against rows
//     that have an id.
func (s *Store) findEnrollmentCode(ctx context.Context, plaintextCode string) (*enrollmentCandidate, error) {
	kind, id := transport.ClassifyEnrollmentCode(plaintextCode)
	var (
		rows *sql.Rows
		err  error
	)
	now := s.clock().UTC().UnixMilli()
	switch kind {
	case transport.EnrollmentCodeIdentified:
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, code_hash, label, expected_host_id, expires_at
			FROM enrollment_codes
			WHERE lookup_id = ? AND consumed_at IS NULL AND expires_at > ?
		`, id, now)
	case transport.EnrollmentCodeLegacy:
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, code_hash, label, expected_host_id, expires_at
			FROM enrollment_codes
			WHERE lookup_id IS NULL AND consumed_at IS NULL AND expires_at > ?
			ORDER BY id ASC
		`, now)
	default:
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("querying enrollment codes: %w", err)
	}

	var matched *enrollmentCandidate
	for rows.Next() {
		if err := ctx.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		var (
			c         enrollmentCandidate
			hash      string
			expiresAt int64
		)
		if err := rows.Scan(&c.id, &hash, &c.code.Label, &c.code.ExpectedHostID, &expiresAt); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scanning enrollment code: %w", err)
		}
		c.code.ExpiresAt = time.UnixMilli(expiresAt).UTC()

		ok, err := transport.VerifyEnrollmentCodeContext(ctx, plaintextCode, hash)
		if err != nil {
			if transport.AbortsVerification(err) {
				rows.Close()
				return nil, err
			}
			// A malformed stored hash is one unusable row, not a reason to
			// abandon the rest of the scan.
			continue
		}
		if ok {
			matched = &c
			break
		}
	}
	iterErr := rows.Err()
	rows.Close()
	if iterErr != nil {
		return nil, fmt.Errorf("iterating enrollment codes: %w", iterErr)
	}
	return matched, nil
}

// consumeCode marks the code used. It reports false when another request got
// there first, or the code expired in the meantime.
func (s *Store) consumeCode(ctx context.Context, db execer, id int64) (bool, error) {
	now := s.clock().UTC().UnixMilli()
	result, err := db.ExecContext(ctx, `
		UPDATE enrollment_codes
		SET consumed_at = ?
		WHERE id = ? AND consumed_at IS NULL AND expires_at > ?
	`, now, id, now)
	if err != nil {
		return false, fmt.Errorf("consuming enrollment code: %w", err)
	}
	affected, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("confirming enrollment code consumption: %w", err)
	}
	return affected > 0, nil
}

// EnrollHost implements transport.EnrollmentStore.
//
// The code is verified first, outside any transaction (Argon2id is slow and
// must not hold the write lock). Everything after that is decided inside one
// transaction whose first statement is the UPDATE that consumes the code, so
// the lock is taken before anything is read and a loser of a race sees the
// winner's rows.
//
// Which hosts exist, for a generic code: any host with at least one row in
// ingest_tokens, revoked or expired credentials included, plus whatever the
// caller's HostExists adds (the relational host table). A revoked host is
// therefore not re-creatable by a generic code: its history stays attached to
// the host_id, and handing it to whichever machine presents the id would be
// exactly the takeover this method exists to prevent. The existence check on
// the token side is the INSERT itself (INSERT ... WHERE NOT EXISTS), so two
// concurrent redemptions for the same new host_id cannot both succeed.
func (s *Store) EnrollHost(ctx context.Context, req transport.EnrollmentRequest) (transport.EnrolledHost, error) {
	if req.Token == "" {
		return transport.EnrolledHost{}, errors.New("refusing to store an empty ingest token")
	}
	matched, err := s.findEnrollmentCode(ctx, req.Code)
	if err != nil {
		return transport.EnrolledHost{}, err
	}
	if matched == nil {
		return transport.EnrolledHost{}, transport.ErrEnrollmentRejected
	}

	bound := matched.code.ExpectedHostID != ""
	hostID := req.PresentedHostID
	if bound {
		if hostID != "" && hostID != matched.code.ExpectedHostID {
			// A code that survived being presented for the wrong host would
			// be a code someone can test host_ids against: it is spent.
			if _, err := s.consumeCode(ctx, s.db, matched.id); err != nil {
				return transport.EnrolledHost{}, err
			}
			return transport.EnrolledHost{}, transport.ErrEnrollmentRejected
		}
		hostID = matched.code.ExpectedHostID
	} else {
		if hostID == "" {
			hostID = req.NewHostID
		}
		if hostID == "" {
			return transport.EnrolledHost{}, errors.New("no host_id to enroll")
		}
		if err := schema.ValidateHostID(hostID); err != nil {
			return transport.EnrolledHost{}, fmt.Errorf("refusing to bind a token to an invalid host_id: %w", err)
		}
		if req.HostExists != nil {
			exists, err := req.HostExists(ctx, hostID)
			if err != nil {
				return transport.EnrolledHost{}, fmt.Errorf("checking whether host %s exists: %w", hostID, err)
			}
			if exists {
				// The answer "this host exists" is given once per code: a
				// refusal spends it, so one valid code cannot probe host ids.
				// Only the request that actually spent the code may give the
				// answer: with N parallel requests on one live code, the
				// others find it already consumed and get the generic
				// rejection.
				spent, err := s.consumeCode(ctx, s.db, matched.id)
				if err != nil {
					return transport.EnrolledHost{}, err
				}
				if !spent {
					return transport.EnrolledHost{}, transport.ErrEnrollmentRejected
				}
				return transport.EnrolledHost{}, transport.ErrHostAlreadyEnrolled
			}
		}
	}

	// Hashed under the enrollment gate and before the code is consumed: a
	// saturated gate (ErrVerifierBusy) then leaves the code unspent, and N
	// parallel requests with one valid code cannot each allocate an Argon2id
	// working set outside the bound.
	hash, err := transport.HashTokenContext(ctx, req.Token)
	if err != nil {
		if transport.AbortsVerification(err) {
			return transport.EnrolledHost{}, err
		}
		return transport.EnrolledHost{}, fmt.Errorf("hashing token: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return transport.EnrolledHost{}, fmt.Errorf("beginning enrollment of host %s: %w", hostID, err)
	}
	defer func() { _ = tx.Rollback() }()

	// The transaction is a deferred BEGIN, so it holds no lock until its
	// first statement. That first statement must stay the UPDATE that
	// consumes the code: a write takes the lock before anything is read,
	// whereas a read first would take a snapshot a concurrent winner could
	// invalidate (SQLITE_BUSY on upgrade) and let a loser decide on stale
	// rows. Do not put a SELECT above it.
	consumed, err := s.consumeCode(ctx, tx, matched.id)
	if err != nil {
		return transport.EnrolledHost{}, err
	}
	if !consumed {
		// Another request consumed it between the scan and this UPDATE.
		return transport.EnrolledHost{}, transport.ErrEnrollmentRejected
	}

	result := transport.EnrolledHost{HostID: hostID, Label: matched.code.Label, Bound: bound}
	createdAt := s.clock().UTC().UnixMilli()
	if bound {
		var previous sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT MAX(id) FROM ingest_tokens WHERE host_id = ?`, hostID).Scan(&previous); err != nil {
			return transport.EnrolledHost{}, fmt.Errorf("reading current token of host %s: %w", hostID, err)
		}
		revoked, err := s.retireHostTokens(ctx, tx, hostID, 0)
		if err != nil {
			return transport.EnrolledHost{}, err
		}
		var from any
		if previous.Valid {
			from = previous.Int64
			result.Replaced = true
		}
		result.RevokedTokens = revoked
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ingest_tokens (host_id, token_hash, created_at, label, rotated_from)
			VALUES (?, ?, ?, ?, ?)
		`, hostID, hash, createdAt, matched.code.Label, from); err != nil {
			return transport.EnrolledHost{}, fmt.Errorf("storing token for host %s: %w", hostID, err)
		}
	} else {
		inserted, err := tx.ExecContext(ctx, `
			INSERT INTO ingest_tokens (host_id, token_hash, created_at, label)
			SELECT ?, ?, ?, ?
			WHERE NOT EXISTS (SELECT 1 FROM ingest_tokens WHERE host_id = ?)
		`, hostID, hash, createdAt, matched.code.Label, hostID)
		if err != nil {
			return transport.EnrolledHost{}, fmt.Errorf("storing token for host %s: %w", hostID, err)
		}
		affected, err := inserted.RowsAffected()
		if err != nil {
			return transport.EnrolledHost{}, fmt.Errorf("confirming token for host %s: %w", hostID, err)
		}
		if affected == 0 {
			// A refusal spends the code, like the callback path above: it is
			// committed with nothing else written. Only a store error rolls
			// back and leaves the code usable.
			if err := tx.Commit(); err != nil {
				return transport.EnrolledHost{}, fmt.Errorf("committing refusal for host %s: %w", hostID, err)
			}
			return transport.EnrolledHost{}, transport.ErrHostAlreadyEnrolled
		}
	}
	if err := tx.Commit(); err != nil {
		return transport.EnrolledHost{}, fmt.Errorf("committing enrollment of host %s: %w", hostID, err)
	}
	return result, nil
}

// PendingEnrollmentCodes reports how many codes are still redeemable. It
// exists for `bita agent list`, which should show that an enrollment was
// started and never finished — the one state no token row records.
func (s *Store) PendingEnrollmentCodes(ctx context.Context) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM enrollment_codes
		WHERE consumed_at IS NULL AND expires_at > ?
	`, s.clock().UTC().UnixMilli()).Scan(&count)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("counting pending enrollment codes: %w", err)
	}
	return count, nil
}
