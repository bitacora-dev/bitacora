package storage

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// ADR-0033 (#194) and ADR-0034 both add columns to the relational layer:
// the inventory header, window and host capabilities on one side, the
// approximate job end on the other. A hub may upgrade from a database that
// already has either set of columns and not the other, so both orders must
// migrate without losing rows. The drop functions remove one set of columns
// from a closed database to reproduce each intermediate layout.
type migrationOrderBackend struct {
	open               func(t *testing.T) Relational
	dropADR0034Column  func(t *testing.T) // leaves a database at #194's layout
	dropADR0033Columns func(t *testing.T) // leaves a database with ADR-0034 but not #194
}

func runMigrationOrderTest(t *testing.T, b migrationOrderBackend) {
	ctx := context.Background()
	windowEnd := time.Now().UTC().Truncate(time.Second)
	started := time.Date(2026, 12, 30, 2, 0, 0, 0, time.UTC)

	failed := sampleRunningJob("job-failed", started, "host-a")
	failed.Status, failed.FinishedAt, failed.ExitCode = schema.JobFailed, started.Add(time.Minute), schema.KnownExitCode(3)

	s := b.open(t)
	if err := s.InsertJob(ctx, failed); err != nil {
		t.Fatalf("inserting job: %v", err)
	}
	if err := s.UpsertInventory(ctx, sampleCPUConsumers("host-a", windowEnd, "init.scope")); err != nil {
		t.Fatalf("inserting measurement inventory: %v", err)
	}
	if err := s.RecordHostCapabilities(ctx, "host-a", []byte(`{}`)); err != nil {
		t.Fatalf("recording host capabilities: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Order 1: the database is at #194's layout (no approximate end column).
	b.dropADR0034Column(t)
	s = b.open(t)
	got, ok, err := s.GetJob(ctx, "host-a", failed.ID)
	if err != nil || !ok || got.Status != schema.JobFailed || got.ExitCode == nil || *got.ExitCode != 3 || got.FinishedAtApproximate {
		t.Fatalf("job lost upgrading from #194's layout: job=%+v ok=%t err=%v", got, ok, err)
	}
	inv, ok, err := s.GetInventory(ctx, "host-a", schema.InventoryCPUConsumers)
	if err != nil || !ok || inv.Attrs[schema.AttrWindowEnd] != windowEnd.Format(time.RFC3339Nano) {
		t.Fatalf("measurement inventory lost upgrading from #194's layout: inv=%+v ok=%t err=%v", inv, ok, err)
	}
	unknown := sampleRunningJob("job-unknown", started.Add(time.Hour), "host-a")
	unknown.Status, unknown.FinishedAt, unknown.FinishedAtApproximate = schema.JobUnknown, started.Add(2*time.Hour), true
	if err := s.InsertJob(ctx, unknown); err != nil {
		t.Fatalf("writing an approximate unknown job after the upgrade: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// Order 2: the database has ADR-0034's column but not #194's.
	b.dropADR0033Columns(t)
	s = b.open(t)
	defer s.Close()
	got, ok, err = s.GetJob(ctx, "host-a", unknown.ID)
	if err != nil || !ok || got.Status != schema.JobUnknown || got.ExitCode != nil || !got.FinishedAtApproximate {
		t.Fatalf("unknown job lost upgrading to #194's layout: job=%+v ok=%t err=%v", got, ok, err)
	}
	if err := s.UpsertInventory(ctx, sampleCPUConsumers("host-a", windowEnd.Add(30*time.Second), "user.slice")); err != nil {
		t.Fatalf("measurement inventory after adding #194's columns: %v", err)
	}
	if err := s.RecordHostCapabilities(ctx, "host-a", []byte(`{}`)); err != nil {
		t.Fatalf("host capabilities after adding #194's columns: %v", err)
	}
}

func TestSQLiteStore_MigratesInEitherUpgradeOrder(t *testing.T) {
	dir := t.TempDir()
	exec := func(t *testing.T, file string, stmts ...string) {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for _, stmt := range stmts {
			if _, err := db.Exec(stmt); err != nil {
				t.Fatalf("%s: %s: %v", file, stmt, err)
			}
		}
	}
	runMigrationOrderTest(t, migrationOrderBackend{
		open: func(t *testing.T) Relational {
			s, err := NewSQLiteStore(dir)
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
		dropADR0034Column: func(t *testing.T) {
			exec(t, "jobs.db",
				`ALTER TABLE jobs DROP COLUMN finished_at_approximate`,
				`DELETE FROM job_schema_migrations WHERE version > 1`)
		},
		dropADR0033Columns: func(t *testing.T) {
			exec(t, "inventory.db",
				`ALTER TABLE inventories DROP COLUMN attrs_json`,
				`ALTER TABLE inventories DROP COLUMN window_end`)
			exec(t, "hosts.db", `ALTER TABLE hosts DROP COLUMN capabilities_json`)
		},
	})
}

// The PostgreSQL variant runs in a schema of its own: other packages share
// the test database concurrently, and dropping a column of the shared jobs
// table would break them.
func TestPostgresStore_MigratesInEitherUpgradeOrder(t *testing.T) {
	dsn := postgresDSN(t)
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schemaName := fmt.Sprintf("migration_order_%d", time.Now().UnixNano())
	if _, err := admin.Exec(`CREATE SCHEMA ` + schemaName); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(`DROP SCHEMA ` + schemaName + ` CASCADE`); err != nil {
			t.Errorf("dropping test schema: %v", err)
		}
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schemaName)
	u.RawQuery = q.Encode()
	scoped := u.String()
	exec := func(t *testing.T, stmts ...string) {
		t.Helper()
		for _, stmt := range stmts {
			if _, err := admin.Exec(stmt); err != nil {
				t.Fatalf("%s: %v", stmt, err)
			}
		}
	}
	runMigrationOrderTest(t, migrationOrderBackend{
		open: func(t *testing.T) Relational {
			s, err := NewPostgresStore(scoped)
			if err != nil {
				t.Fatal(err)
			}
			return s
		},
		dropADR0034Column: func(t *testing.T) {
			exec(t, `ALTER TABLE `+schemaName+`.jobs DROP COLUMN finished_at_approximate`)
		},
		dropADR0033Columns: func(t *testing.T) {
			exec(t,
				`ALTER TABLE `+schemaName+`.inventories DROP COLUMN attrs_json`,
				`ALTER TABLE `+schemaName+`.inventories DROP COLUMN window_end`,
				`ALTER TABLE `+schemaName+`.hosts DROP COLUMN capabilities_json`)
		},
	})
}
