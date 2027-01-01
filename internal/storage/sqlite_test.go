package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func newTestStore(t *testing.T) *SQLiteStore {
	t.Helper()
	s, err := NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatalf("unexpected error opening store: %v", err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("unexpected error closing store: %v", err)
		}
	})
	return s
}

// TestSQLiteStore_Conformance holds SQLite to the same Relational contract
// PostgresStore is held to (ADR-0003).
func TestSQLiteStore_Conformance(t *testing.T) {
	runConformanceTests(t, func(t *testing.T) Relational {
		return newTestStore(t)
	})
}

// TestSQLiteStore_ListEventsAcrossMonthsUsesAttach is SQLite-specific: it
// exercises the monthly-file-per-database implementation detail (ATTACH
// DATABASE), which isn't part of the Relational contract itself — nothing
// says PostgresStore must partition by month the same way.
func TestSQLiteStore_ListEventsAcrossMonthsUsesAttach(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()

	july := time.Date(2026, 7, 15, 12, 0, 0, 0, time.UTC)
	august := time.Date(2026, 8, 15, 12, 0, 0, 0, time.UTC)

	if err := s.InsertEvent(ctx, sampleEvent("evt-july", july, "host-a")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := s.InsertEvent(ctx, sampleEvent("evt-august", august, "host-a")); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	got, err := s.ListEvents(ctx, july.Add(-time.Hour), august.Add(time.Hour), "host-a")
	if err != nil {
		t.Fatalf("unexpected error listing across months: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 events spanning July and August, got %d", len(got))
	}
	if got[0].ID != "evt-july" || got[1].ID != "evt-august" {
		t.Fatalf("expected chronological order july-then-august, got %+v", got)
	}
}

func TestSQLiteStore_MigratesLegacyTerminalJobs(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE jobs (id TEXT PRIMARY KEY, job_name TEXT NOT NULL, host_id TEXT NOT NULL, started_at INTEGER NOT NULL, finished_at INTEGER NOT NULL, duration_seconds REAL NOT NULL, status TEXT NOT NULL, exit_code INTEGER NOT NULL, signal TEXT, stats_json TEXT, schema INTEGER NOT NULL); INSERT INTO jobs VALUES ('legacy','backup','host-a',1000,2000,1,'success',0,NULL,NULL,1)`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	job, ok, err := s.GetJob(context.Background(), "host-a", "legacy")
	if err != nil || !ok || job.Status != schema.JobSuccess || job.FinishedAt.UnixMilli() != 2000 {
		t.Fatalf("legacy job was not preserved: job=%+v ok=%t err=%v", job, ok, err)
	}
}

func countMonthFiles(t *testing.T, dir string) int {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, "events-*.db"))
	if err != nil {
		t.Fatal(err)
	}
	return len(files)
}

// TestSQLiteStore_ListEventPageRejectsOversizedRange pins SEC-15: a read must
// not be able to open (and thereby create) one SQLite file per month of an
// arbitrary range.
func TestSQLiteStore_ListEventPageRejectsOversizedRange(t *testing.T) {
	dir := t.TempDir()
	s, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	from := time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, _, err := s.ListEventPage(context.Background(), from, to, "host-a", "", "", 10, 0); err == nil {
		t.Fatal("expected an oversized range to be rejected")
	}
	if n := countMonthFiles(t, dir); n != 0 {
		t.Fatalf("a rejected read must not create month files, found %d", n)
	}
}

// TestSQLiteStore_ListEventPageDoesNotCreateEmptyMonths pins SEC-15: reading
// months that hold no data must not create their database files.
func TestSQLiteStore_ListEventPageDoesNotCreateEmptyMonths(t *testing.T) {
	dir := t.TempDir()
	s, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ts := time.Date(2026, 8, 25, 1, 5, 12, 0, time.UTC)
	if err := s.InsertEvent(context.Background(), sampleEvent("e1", ts, "host-a")); err != nil {
		t.Fatal(err)
	}
	before := countMonthFiles(t, dir)

	from := time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 9, 0, 0, 0, 0, time.UTC)
	page, total, err := s.ListEventPage(context.Background(), from, to, "host-a", "", "", 10, 0)
	if err != nil {
		t.Fatalf("listing: %v", err)
	}
	if total != 1 || len(page) != 1 {
		t.Fatalf("expected the one stored event, got total=%d page=%d", total, len(page))
	}
	if after := countMonthFiles(t, dir); after != before {
		t.Fatalf("read created month files: before=%d after=%d", before, after)
	}

	// A range with no data at all is an empty page, not an error.
	page, total, err = s.ListEventPage(context.Background(), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 20, 0, 0, 0, 0, time.UTC), "host-a", "", "", 10, 0)
	if err != nil || total != 0 || len(page) != 0 {
		t.Fatalf("expected an empty page, got total=%d page=%d err=%v", total, len(page), err)
	}
	if after := countMonthFiles(t, dir); after != before {
		t.Fatalf("empty read created month files: before=%d after=%d", before, after)
	}
}

func TestMonthsBetween_MonthEndStartsDoNotSkipMonths(t *testing.T) {
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	cases := []struct {
		name string
		from time.Time
		to   time.Time
		want []string
	}{
		{"jan31", day(2026, 1, 31), day(2026, 1, 31).Add(31 * 24 * time.Hour), []string{"2026-01", "2026-02", "2026-03"}},
		{"jan30", day(2026, 1, 30), day(2026, 1, 30).Add(31 * 24 * time.Hour), []string{"2026-01", "2026-02", "2026-03"}},
		{"jan29", day(2026, 1, 29), day(2026, 1, 29).Add(31 * 24 * time.Hour), []string{"2026-01", "2026-02", "2026-03"}},
		{"leap jan31", day(2028, 1, 31), day(2028, 1, 31).Add(31 * 24 * time.Hour), []string{"2028-01", "2028-02", "2028-03"}},
		{"leap jan29 ends on Feb 29", day(2028, 1, 29), day(2028, 1, 29).Add(31 * 24 * time.Hour), []string{"2028-01", "2028-02"}},
		{"leap jan29 to mar 1", day(2028, 1, 29), day(2028, 3, 1), []string{"2028-01", "2028-02", "2028-03"}},
		{"same month", day(2026, 5, 3), day(2026, 5, 20), []string{"2026-05"}},
		{"year end", day(2026, 12, 31), day(2026, 12, 31).Add(31 * 24 * time.Hour), []string{"2026-12", "2027-01"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := monthsBetween(tc.from, tc.to)
			if len(got) != len(tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("got %v, want %v", got, tc.want)
				}
			}
		})
	}
}

// An inventory.db and a hosts.db written before ADR-0033 lack the header,
// window and capability columns; opening them must add the columns, keep
// the stored rows and accept a measurement inventory.
func TestSQLiteStore_MigratesPreADR0033Databases(t *testing.T) {
	dir := t.TempDir()
	legacy, err := sql.Open("sqlite", filepath.Join(dir, "inventory.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`CREATE TABLE inventories (host_id TEXT NOT NULL, kind TEXT NOT NULL, reported_at INTEGER NOT NULL, schema INTEGER NOT NULL, items_json TEXT NOT NULL, PRIMARY KEY (host_id, kind))`,
		`INSERT INTO inventories VALUES ('host-a', 'share', 1, 1, '[{"id":"isos","name":"ISOs"}]')`,
	} {
		if _, err := legacy.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	legacy.Close()
	legacyHosts, err := sql.Open("sqlite", filepath.Join(dir, "hosts.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := legacyHosts.Exec(`CREATE TABLE hosts (id TEXT PRIMARY KEY, name TEXT NOT NULL DEFAULT '', hostname TEXT NOT NULL DEFAULT '', agent_version TEXT NOT NULL DEFAULT '', last_seen_at INTEGER)`); err != nil {
		t.Fatal(err)
	}
	legacyHosts.Close()

	s, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	got, ok, err := s.GetInventory(ctx, "host-a", "share")
	if err != nil || !ok || got.Items[0].ID != "isos" {
		t.Fatalf("legacy row: %+v ok=%t err=%v", got, ok, err)
	}
	if err := s.UpsertInventory(ctx, sampleCPUConsumers("host-a", time.Date(2026, 12, 30, 10, 0, 30, 0, time.UTC), "init.scope")); err != nil {
		t.Fatalf("measurement inventory on a migrated db: %v", err)
	}
	if err := s.RecordHostCapabilities(ctx, "host-a", []byte(`{}`)); err != nil {
		t.Fatalf("capabilities on a migrated hosts db: %v", err)
	}
}

// jobNullColumns reports whether finished_at and exit_code are SQL NULL for
// a stored job: the conformance suite checks the column, not only the Go
// value, so a sentinel such as 0 or the zero instant cannot pass for NULL.
func (s *SQLiteStore) jobNullColumns(ctx context.Context, hostID, jobID string) (bool, bool, error) {
	db, err := s.jobsDatabase()
	if err != nil {
		return false, false, err
	}
	var finishedNull, exitNull bool
	err = db.QueryRowContext(ctx, `SELECT finished_at IS NULL, exit_code IS NULL FROM jobs WHERE id=? AND host_id=?`, jobID, hostID).Scan(&finishedNull, &exitNull)
	return finishedNull, exitNull, err
}

// A jobs.db created before ADR-0034 (schema version 1) gains the
// finished_at_approximate column without losing or altering its rows.
func TestSQLiteStore_MigratesVersionOneJobsToApproximateEnd(t *testing.T) {
	dir := t.TempDir()
	db, err := sql.Open("sqlite", filepath.Join(dir, "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range append([]string{`CREATE TABLE job_schema_migrations (version INTEGER PRIMARY KEY)`, `INSERT INTO job_schema_migrations(version) VALUES (1)`}, sqliteJobSchema...) {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO jobs (id,job_name,host_id,started_at,finished_at,duration_seconds,status,exit_code,schema) VALUES ('v1','backup','host-a',1000,2000,1,'failed',3,1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	s, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	job, ok, err := s.GetJob(context.Background(), "host-a", "v1")
	if err != nil || !ok || job.Status != schema.JobFailed || job.ExitCode == nil || *job.ExitCode != 3 || job.FinishedAtApproximate {
		_ = s.Close()
		t.Fatalf("version 1 job was not preserved: job=%+v ok=%t err=%v", job, ok, err)
	}
	approx := sampleRunningJob("v2", time.UnixMilli(5000).UTC(), "host-a")
	approx.Status, approx.FinishedAt, approx.FinishedAtApproximate = schema.JobKilled, time.UnixMilli(6000).UTC(), true
	if err := s.InsertJob(context.Background(), approx); err != nil {
		_ = s.Close()
		t.Fatalf("writing the new column after migrating: %v", err)
	}
	// Reopening an already-migrated database is a no-op.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s2.Close() })
	got, ok, err := s2.GetJob(context.Background(), "host-a", "v2")
	if err != nil || !ok || !got.FinishedAtApproximate {
		t.Fatalf("approximate end lost after reopening: job=%+v ok=%t err=%v", got, ok, err)
	}
}
