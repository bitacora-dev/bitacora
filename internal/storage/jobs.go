package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// jobSchemaVersion 1 made finished_at, duration_seconds and exit_code
// nullable; 2 adds finished_at_approximate (ADR-0034).
const jobSchemaVersion = 2

// sqliteJobSchemaV2 upgrades a version 1 jobs table in place.
const sqliteJobSchemaV2 = `ALTER TABLE jobs ADD COLUMN finished_at_approximate INTEGER NOT NULL DEFAULT 0`

// jobColumns is the column list every job read selects, in scanJob's order.
const jobColumns = `id,job_name,host_id,started_at,finished_at,duration_seconds,status,exit_code,signal,stats_json,peer_host_id,trigger,next_expected,log_refs_json,schema,finished_at_approximate`

var sqliteJobSchema = []string{
	`CREATE TABLE IF NOT EXISTS jobs (id TEXT PRIMARY KEY, job_name TEXT NOT NULL, host_id TEXT NOT NULL, started_at INTEGER NOT NULL, finished_at INTEGER, duration_seconds REAL, status TEXT NOT NULL, exit_code INTEGER, signal TEXT, stats_json TEXT, peer_host_id TEXT, trigger TEXT, next_expected INTEGER, log_refs_json TEXT, schema INTEGER NOT NULL)`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_host_finished ON jobs(host_id, finished_at)`,
	`CREATE INDEX IF NOT EXISTS idx_jobs_host_status_started ON jobs(host_id, status, started_at DESC)`,
	`CREATE TABLE IF NOT EXISTS job_output (job_id TEXT NOT NULL, sequence INTEGER NOT NULL, ts INTEGER NOT NULL, stream TEXT NOT NULL, message TEXT NOT NULL, PRIMARY KEY (job_id, sequence), FOREIGN KEY(job_id) REFERENCES jobs(id))`,
}

func (s *SQLiteStore) jobsDatabase() (*sql.DB, error) {
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if s.jobsDB != nil {
		return s.jobsDB, nil
	}
	db, err := sql.Open("sqlite", filepath.Join(s.dir, "jobs.db"))
	if err != nil {
		return nil, err
	}
	for _, pragma := range []string{"PRAGMA journal_mode=WAL", "PRAGMA synchronous=NORMAL", "PRAGMA busy_timeout=5000"} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, err
		}
	}
	if err := migrateSQLiteJobs(db); err != nil {
		db.Close()
		return nil, err
	}
	s.jobsDB = db
	return db, nil
}

func migrateSQLiteJobs(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS job_schema_migrations (version INTEGER PRIMARY KEY)`); err != nil {
		return err
	}
	var version int
	if err := db.QueryRow(`SELECT COALESCE(MAX(version), 0) FROM job_schema_migrations`).Scan(&version); err != nil {
		return err
	}
	if version >= jobSchemaVersion {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	fail := func(err error) error { _ = tx.Rollback(); return err }
	if version < 1 {
		if err := migrateSQLiteJobsToV1(tx); err != nil {
			return fail(err)
		}
	}
	if _, err := tx.Exec(sqliteJobSchemaV2); err != nil {
		return fail(err)
	}
	if _, err := tx.Exec(`INSERT INTO job_schema_migrations(version) VALUES (?)`, jobSchemaVersion); err != nil {
		return fail(err)
	}
	return tx.Commit()
}

// migrateSQLiteJobsToV1 rebuilds a version 0 jobs table, whose end, duration
// and exit code columns were NOT NULL, into the version 1 layout.
func migrateSQLiteJobsToV1(tx *sql.Tx) error {
	var exists int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='jobs'`).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		if _, err := tx.Exec(`ALTER TABLE jobs RENAME TO jobs_legacy_v0`); err != nil {
			return err
		}
	}
	for _, stmt := range sqliteJobSchema {
		if _, err := tx.Exec(stmt); err != nil {
			return err
		}
	}
	if exists != 0 {
		if _, err := tx.Exec(`INSERT INTO jobs (id,job_name,host_id,started_at,finished_at,duration_seconds,status,exit_code,signal,stats_json,schema) SELECT id,job_name,host_id,started_at,finished_at,duration_seconds,status,exit_code,signal,stats_json,schema FROM jobs_legacy_v0`); err != nil {
			return err
		}
		if _, err := tx.Exec(`DROP TABLE jobs_legacy_v0`); err != nil {
			return err
		}
	}
	return nil
}

func (s *SQLiteStore) InsertJob(ctx context.Context, job schema.Job) error {
	if job.Status == schema.JobRunning {
		return s.CreateJob(ctx, job)
	}
	if err := job.Validate(); err != nil {
		return fmt.Errorf("invalid job: %w", err)
	}
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.jobsDatabase()
		if err != nil {
			return err
		}
		stats, refs, err := marshalJobFields(job)
		if err != nil {
			return err
		}
		// A terminal job finishes the running job of the same host with that id
		// (jobs are reported running first, then terminal, through this same
		// ingest path). Anything else that already exists is left as it is:
		// terminal is final, and another host cannot rewrite this host's job.
		_, err = db.ExecContext(ctx, `INSERT INTO jobs (id,job_name,host_id,started_at,finished_at,duration_seconds,status,exit_code,signal,stats_json,peer_host_id,trigger,next_expected,log_refs_json,schema,finished_at_approximate) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET finished_at=excluded.finished_at,finished_at_approximate=excluded.finished_at_approximate,duration_seconds=excluded.duration_seconds,status=excluded.status,exit_code=excluded.exit_code,signal=excluded.signal,stats_json=CASE WHEN jobs.job_name IN ('refresh-package-cache','apply-pending-package-updates') THEN jobs.stats_json ELSE excluded.stats_json END,peer_host_id=excluded.peer_host_id,trigger=excluded.trigger,next_expected=excluded.next_expected,log_refs_json=excluded.log_refs_json,schema=excluded.schema WHERE jobs.status='running' AND jobs.host_id=excluded.host_id`, job.ID, job.JobName, job.HostID, job.StartedAt.UnixMilli(), nullableMillis(job.FinishedAt), nullableDuration(job), string(job.Status), nullableExitCode(job.ExitCode), job.Signal, stats, job.PeerHostID, job.Trigger, nullableMillis(job.NextExpected), refs, job.Schema, job.FinishedAtApproximate)
		return err
	})
}

func (s *SQLiteStore) CreateJob(ctx context.Context, job schema.Job) error {
	if job.Status != schema.JobRunning {
		return fmt.Errorf("%w: create requires running", ErrJobTransition)
	}
	if err := job.Validate(); err != nil {
		return fmt.Errorf("invalid job: %w", err)
	}
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.jobsDatabase()
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `INSERT INTO jobs (id,job_name,host_id,started_at,status,schema,trigger) VALUES (?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET started_at=CASE WHEN jobs.trigger='package-order-picked' AND excluded.trigger IN ('systemd-path','package-order-active') THEN excluded.started_at ELSE jobs.started_at END,trigger=excluded.trigger,stats_json=CASE WHEN jobs.trigger='package-order-picked' THEN json_object('picked_up_at_ms',jobs.started_at) ELSE jobs.stats_json END WHERE jobs.host_id=excluded.host_id AND jobs.job_name=excluded.job_name AND jobs.status='running' AND jobs.trigger IN ('package-order-picked','systemd-path','package-order-active','package-order-stalled') AND (excluded.trigger IN ('package-order-active','package-order-stalled') OR (excluded.trigger='systemd-path' AND jobs.trigger='package-order-picked')) AND jobs.job_name IN ('refresh-package-cache','apply-pending-package-updates')`, job.ID, job.JobName, job.HostID, job.StartedAt.UnixMilli(), string(job.Status), job.Schema, job.Trigger)
		return err
	})
}

func (s *SQLiteStore) FinishJob(ctx context.Context, job schema.Job) error {
	if !job.Status.Terminal() {
		return fmt.Errorf("%w: finish requires a terminal status", ErrJobTransition)
	}
	if err := job.Validate(); err != nil {
		return fmt.Errorf("invalid job: %w", err)
	}
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.jobsDatabase()
		if err != nil {
			return err
		}
		stats, refs, err := marshalJobFields(job)
		if err != nil {
			return err
		}
		res, err := db.ExecContext(ctx, `UPDATE jobs SET finished_at=?,duration_seconds=?,status=?,exit_code=?,signal=?,stats_json=?,peer_host_id=?,trigger=?,next_expected=?,log_refs_json=?,schema=?,finished_at_approximate=? WHERE id=? AND host_id=? AND status='running'`, nullableMillis(job.FinishedAt), nullableDuration(job), string(job.Status), nullableExitCode(job.ExitCode), job.Signal, stats, job.PeerHostID, job.Trigger, nullableMillis(job.NextExpected), refs, job.Schema, job.FinishedAtApproximate, job.ID, job.HostID)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 1 {
			return nil
		}
		existing, ok, err := getSQLiteJob(ctx, db, job.HostID, job.ID)
		if err != nil {
			return err
		}
		if ok && jobsEqual(existing, job) {
			return nil
		}
		return fmt.Errorf("%w: job %q is not running", ErrJobTransition, job.ID)
	})
}

func (s *SQLiteStore) GetJob(ctx context.Context, hostID, jobID string) (schema.Job, bool, error) {
	db, err := s.jobsDatabase()
	if err != nil {
		return schema.Job{}, false, err
	}
	return getSQLiteJob(ctx, db, hostID, jobID)
}

func (s *SQLiteStore) ListJobs(ctx context.Context, from, to time.Time, hostID string) ([]schema.Job, error) {
	db, err := s.jobsDatabase()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE host_id=? AND (finished_at BETWEEN ? AND ? OR (finished_at IS NULL AND status='unknown' AND started_at BETWEEN ? AND ?)) ORDER BY COALESCE(finished_at, started_at) DESC`, hostID, from.UnixMilli(), to.UnixMilli(), from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectJobs(rows)
}

// ListLatestJobs implements Relational. Jobs live in one unsharded file, so
// unlike ListLatestEvents this is a single ordered query.
func (s *SQLiteStore) ListLatestJobs(ctx context.Context, hostID string, limit int) ([]schema.Job, error) {
	if limit <= 0 {
		return []schema.Job{}, nil
	}
	db, err := s.jobsDatabase()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE (?='' OR host_id=?) ORDER BY COALESCE(finished_at, started_at) DESC, id DESC LIMIT ?`, hostID, hostID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectJobs(rows)
}

// LatestJobsByName implements Relational: one indexed-prefix (host_id) lookup
// per name, newest started_at first. The number of declared jobs is small, so
// this stays cheaper than a grouped scan and needs no new index.
func (s *SQLiteStore) LatestJobsByName(ctx context.Context, hostID string, names []string) ([]schema.Job, error) {
	db, err := s.jobsDatabase()
	if err != nil {
		return nil, err
	}
	jobs := []schema.Job{}
	for _, name := range names {
		row := db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE host_id=? AND job_name=? ORDER BY started_at DESC, id DESC LIMIT 1`, hostID, name)
		job, ok, err := scanJob(row)
		if err != nil {
			return nil, err
		}
		if ok {
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}

func (s *SQLiteStore) AppendJobOutput(ctx context.Context, hostID string, line schema.JobOutputLine) error {
	if err := line.Validate(); err != nil {
		return fmt.Errorf("invalid job output: %w", err)
	}
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.jobsDatabase()
		if err != nil {
			return err
		}
		var status string
		err = db.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id=? AND host_id=?`, line.JobID, hostID).Scan(&status)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: job %q does not exist", ErrJobTransition, line.JobID)
		}
		if err != nil {
			return err
		}
		if status != string(schema.JobRunning) {
			return fmt.Errorf("%w: job %q is terminal", ErrJobTransition, line.JobID)
		}
		_, err = db.ExecContext(ctx, `INSERT INTO job_output (job_id,sequence,ts,stream,message) VALUES (?,?,?,?,?) ON CONFLICT(job_id,sequence) DO NOTHING`, line.JobID, line.Sequence, line.TS.UnixMilli(), line.Stream, line.Message)
		return err
	})
}

func (s *SQLiteStore) ListJobOutput(ctx context.Context, hostID, jobID string, afterSequence int64, limit int) ([]schema.JobOutputLine, int64, error) {
	if afterSequence < 0 || limit < 1 || limit > 500 {
		return nil, 0, fmt.Errorf("invalid output cursor or limit")
	}
	db, err := s.jobsDatabase()
	if err != nil {
		return nil, 0, err
	}
	if _, ok, err := getSQLiteJob(ctx, db, hostID, jobID); err != nil || !ok {
		return nil, afterSequence, err
	}
	rows, err := db.QueryContext(ctx, `SELECT job_id,sequence,ts,stream,message FROM job_output WHERE job_id=? AND sequence>? ORDER BY sequence ASC LIMIT ?`, jobID, afterSequence, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	lines := []schema.JobOutputLine{}
	next := afterSequence
	for rows.Next() {
		var line schema.JobOutputLine
		var millis int64
		if err := rows.Scan(&line.JobID, &line.Sequence, &millis, &line.Stream, &line.Message); err != nil {
			return nil, 0, err
		}
		line.TS = time.UnixMilli(millis).UTC()
		lines = append(lines, line)
		next = line.Sequence
	}
	return lines, next, rows.Err()
}

func marshalJobFields(job schema.Job) (string, string, error) {
	stats, err := json.Marshal(job.Stats)
	if err != nil {
		return "", "", err
	}
	refs, err := json.Marshal(job.LogRefs)
	if err != nil {
		return "", "", err
	}
	return string(stats), string(refs), nil
}

// nullableExitCode stores a missing exit code as NULL, never as 0.
func nullableExitCode(code *int) any {
	if code == nil {
		return nil
	}
	return *code
}

// nullableDuration stores no duration for a job whose end was not observed:
// a duration that cannot be known is NULL, not 0 seconds.
func nullableDuration(job schema.Job) any {
	if job.FinishedAt.IsZero() {
		return nil
	}
	return job.DurationSecond
}

func nullableMillis(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UnixMilli()
}

func getSQLiteJob(ctx context.Context, db *sql.DB, hostID, jobID string) (schema.Job, bool, error) {
	row := db.QueryRowContext(ctx, `SELECT `+jobColumns+` FROM jobs WHERE id=? AND host_id=?`, jobID, hostID)
	return scanJob(row)
}

type jobRow interface{ Scan(...any) error }

// collectJobs drains a job result set. Both backends and both list queries
// scan the same columns, so the loop lives here instead of four times over.
func collectJobs(rows *sql.Rows) ([]schema.Job, error) {
	jobs := []schema.Job{}
	for rows.Next() {
		j, _, err := scanJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, j)
	}
	return jobs, rows.Err()
}

func scanJob(row jobRow) (schema.Job, bool, error) {
	var j schema.Job
	var started int64
	var finished, next sql.NullInt64
	var duration sql.NullFloat64
	var exit sql.NullInt64
	var signal, stats, peer, trigger, refs sql.NullString
	err := row.Scan(&j.ID, &j.JobName, &j.HostID, &started, &finished, &duration, &j.Status, &exit, &signal, &stats, &peer, &trigger, &next, &refs, &j.Schema, &j.FinishedAtApproximate)
	if errors.Is(err, sql.ErrNoRows) {
		return schema.Job{}, false, nil
	}
	if err != nil {
		return schema.Job{}, false, err
	}
	j.StartedAt = time.UnixMilli(started).UTC()
	if finished.Valid {
		j.FinishedAt = time.UnixMilli(finished.Int64).UTC()
	}
	if duration.Valid {
		j.DurationSecond = duration.Float64
	}
	if exit.Valid {
		j.ExitCode = schema.KnownExitCode(int(exit.Int64))
	}
	if signal.Valid {
		j.Signal = signal.String
	}
	if peer.Valid {
		j.PeerHostID = peer.String
	}
	if trigger.Valid {
		j.Trigger = trigger.String
	}
	if next.Valid {
		j.NextExpected = time.UnixMilli(next.Int64).UTC()
	}
	if stats.Valid && stats.String != "" && stats.String != "null" {
		if err := json.Unmarshal([]byte(stats.String), &j.Stats); err != nil {
			return schema.Job{}, false, err
		}
	}
	if refs.Valid && refs.String != "" && refs.String != "null" {
		if err := json.Unmarshal([]byte(refs.String), &j.LogRefs); err != nil {
			return schema.Job{}, false, err
		}
	}
	return j, true, nil
}

// jobsEqual reports whether a replayed terminal job matches the stored one.
// Exit codes compare by value, with a missing code equal only to another
// missing code.
func jobsEqual(a, b schema.Job) bool {
	return a.ID == b.ID && a.HostID == b.HostID && a.Status == b.Status && a.FinishedAt.Equal(b.FinishedAt) && a.FinishedAtApproximate == b.FinishedAtApproximate && a.DurationSecond == b.DurationSecond && exitCodesEqual(a.ExitCode, b.ExitCode) && a.Signal == b.Signal
}

func exitCodesEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
