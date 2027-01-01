package storage

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// postgresJobColumns is jobColumns with the JSONB columns read as text.
const postgresJobColumns = `id,job_name,host_id,started_at,finished_at,duration_seconds,status,exit_code,signal,stats_json::text,peer_host_id,trigger,next_expected,log_refs_json::text,schema,finished_at_approximate`

func (s *PostgresStore) InsertJob(ctx context.Context, job schema.Job) error {
	if job.Status == schema.JobRunning {
		return s.CreateJob(ctx, job)
	}
	if err := job.Validate(); err != nil {
		return fmt.Errorf("invalid job: %w", err)
	}
	stats, refs, err := marshalJobFields(job)
	if err != nil {
		return err
	}
	// A terminal job finishes the running job of the same host with that id
	// (jobs are reported running first, then terminal, through this same
	// ingest path). Anything else that already exists is left as it is:
	// terminal is final, and another host cannot rewrite this host's job.
	_, err = s.db.ExecContext(ctx, `INSERT INTO jobs (id,job_name,host_id,started_at,finished_at,duration_seconds,status,exit_code,signal,stats_json,peer_host_id,trigger,next_expected,log_refs_json,schema,finished_at_approximate) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16) ON CONFLICT(id) DO UPDATE SET finished_at=excluded.finished_at,finished_at_approximate=excluded.finished_at_approximate,duration_seconds=excluded.duration_seconds,status=excluded.status,exit_code=excluded.exit_code,signal=excluded.signal,stats_json=CASE WHEN jobs.job_name IN ('refresh-package-cache','apply-pending-package-updates') THEN jobs.stats_json ELSE excluded.stats_json END,peer_host_id=excluded.peer_host_id,trigger=excluded.trigger,next_expected=excluded.next_expected,log_refs_json=excluded.log_refs_json,schema=excluded.schema WHERE jobs.status='running' AND jobs.host_id=excluded.host_id`, job.ID, job.JobName, job.HostID, job.StartedAt.UnixMilli(), nullableMillis(job.FinishedAt), nullableDuration(job), string(job.Status), nullableExitCode(job.ExitCode), job.Signal, stats, job.PeerHostID, job.Trigger, nullableMillis(job.NextExpected), refs, job.Schema, job.FinishedAtApproximate)
	return err
}

func (s *PostgresStore) CreateJob(ctx context.Context, job schema.Job) error {
	if job.Status != schema.JobRunning {
		return fmt.Errorf("%w: create requires running", ErrJobTransition)
	}
	if err := job.Validate(); err != nil {
		return fmt.Errorf("invalid job: %w", err)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO jobs (id,job_name,host_id,started_at,status,schema,trigger) VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(id) DO UPDATE SET started_at=CASE WHEN jobs.trigger='package-order-picked' AND excluded.trigger IN ('systemd-path','package-order-active') THEN excluded.started_at ELSE jobs.started_at END,trigger=excluded.trigger,stats_json=CASE WHEN jobs.trigger='package-order-picked' THEN jsonb_build_object('picked_up_at_ms',jobs.started_at) ELSE jobs.stats_json END WHERE jobs.host_id=excluded.host_id AND jobs.job_name=excluded.job_name AND jobs.status='running' AND jobs.trigger IN ('package-order-picked','systemd-path','package-order-active','package-order-stalled') AND (excluded.trigger IN ('package-order-active','package-order-stalled') OR (excluded.trigger='systemd-path' AND jobs.trigger='package-order-picked')) AND jobs.job_name IN ('refresh-package-cache','apply-pending-package-updates')`, job.ID, job.JobName, job.HostID, job.StartedAt.UnixMilli(), string(job.Status), job.Schema, job.Trigger)
	return err
}

func (s *PostgresStore) FinishJob(ctx context.Context, job schema.Job) error {
	if !job.Status.Terminal() {
		return fmt.Errorf("%w: finish requires terminal status", ErrJobTransition)
	}
	if err := job.Validate(); err != nil {
		return fmt.Errorf("invalid job: %w", err)
	}
	stats, refs, err := marshalJobFields(job)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx, `UPDATE jobs SET finished_at=$1,duration_seconds=$2,status=$3,exit_code=$4,signal=$5,stats_json=$6,peer_host_id=$7,trigger=$8,next_expected=$9,log_refs_json=$10,schema=$11,finished_at_approximate=$12 WHERE id=$13 AND host_id=$14 AND status='running'`, nullableMillis(job.FinishedAt), nullableDuration(job), string(job.Status), nullableExitCode(job.ExitCode), job.Signal, stats, job.PeerHostID, job.Trigger, nullableMillis(job.NextExpected), refs, job.Schema, job.FinishedAtApproximate, job.ID, job.HostID)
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
	existing, ok, err := s.GetJob(ctx, job.HostID, job.ID)
	if err != nil {
		return err
	}
	if ok && jobsEqual(existing, job) {
		return nil
	}
	return fmt.Errorf("%w: job %q is not running", ErrJobTransition, job.ID)
}

func (s *PostgresStore) GetJob(ctx context.Context, hostID, jobID string) (schema.Job, bool, error) {
	return scanJob(s.db.QueryRowContext(ctx, `SELECT `+postgresJobColumns+` FROM jobs WHERE id=$1 AND host_id=$2`, jobID, hostID))
}

func (s *PostgresStore) AppendJobOutput(ctx context.Context, hostID string, line schema.JobOutputLine) error {
	if err := line.Validate(); err != nil {
		return fmt.Errorf("invalid job output: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM jobs WHERE id=$1 AND host_id=$2 FOR UPDATE`, line.JobID, hostID).Scan(&status)
	if err == sql.ErrNoRows {
		return fmt.Errorf("%w: job %q does not exist", ErrJobTransition, line.JobID)
	}
	if err != nil {
		return err
	}
	if status != string(schema.JobRunning) {
		return fmt.Errorf("%w: job %q is terminal", ErrJobTransition, line.JobID)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO job_output (job_id,sequence,ts,stream,message) VALUES ($1,$2,$3,$4,$5) ON CONFLICT(job_id,sequence) DO NOTHING`, line.JobID, line.Sequence, line.TS.UnixMilli(), line.Stream, line.Message); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *PostgresStore) ListJobOutput(ctx context.Context, hostID, jobID string, afterSequence int64, limit int) ([]schema.JobOutputLine, int64, error) {
	if afterSequence < 0 || limit < 1 || limit > 500 {
		return nil, 0, fmt.Errorf("invalid output cursor or limit")
	}
	if _, ok, err := s.GetJob(ctx, hostID, jobID); err != nil || !ok {
		return nil, afterSequence, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT job_id,sequence,ts,stream,message FROM job_output WHERE job_id=$1 AND sequence>$2 ORDER BY sequence ASC LIMIT $3`, jobID, afterSequence, limit)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	lines := []schema.JobOutputLine{}
	next := afterSequence
	for rows.Next() {
		var line schema.JobOutputLine
		var ms int64
		if err := rows.Scan(&line.JobID, &line.Sequence, &ms, &line.Stream, &line.Message); err != nil {
			return nil, 0, err
		}
		line.TS = time.UnixMilli(ms).UTC()
		lines = append(lines, line)
		next = line.Sequence
	}
	return lines, next, rows.Err()
}

func (s *PostgresStore) ListJobs(ctx context.Context, from, to time.Time, hostID string) ([]schema.Job, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+postgresJobColumns+` FROM jobs WHERE host_id=$1 AND (finished_at BETWEEN $2 AND $3 OR (finished_at IS NULL AND status='unknown' AND started_at BETWEEN $2 AND $3)) ORDER BY COALESCE(finished_at, started_at) DESC`, hostID, from.UnixMilli(), to.UnixMilli())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectJobs(rows)
}

// ListLatestJobs implements Relational.
func (s *PostgresStore) ListLatestJobs(ctx context.Context, hostID string, limit int) ([]schema.Job, error) {
	if limit <= 0 {
		return []schema.Job{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+postgresJobColumns+` FROM jobs WHERE ($1='' OR host_id=$1) ORDER BY COALESCE(finished_at, started_at) DESC, id DESC LIMIT $2`, hostID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return collectJobs(rows)
}

// LatestJobsByName implements Relational; see the SQLite implementation.
func (s *PostgresStore) LatestJobsByName(ctx context.Context, hostID string, names []string) ([]schema.Job, error) {
	jobs := []schema.Job{}
	for _, name := range names {
		job, ok, err := scanJob(s.db.QueryRowContext(ctx, `SELECT `+postgresJobColumns+` FROM jobs WHERE host_id=$1 AND job_name=$2 ORDER BY started_at DESC, id DESC LIMIT 1`, hostID, name))
		if err != nil {
			return nil, err
		}
		if ok {
			jobs = append(jobs, job)
		}
	}
	return jobs, nil
}
