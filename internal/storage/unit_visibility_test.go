package storage

import (
	"context"
	"testing"
)

func TestSQLiteUnitVisibilityPersists(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	s, err := NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.SetUnitVisibility(ctx, "a", "backup.timer", true); err != nil {
		t.Fatal(err)
	}
	if err = s.SetUnitVisibility(ctx, "b", "backup.timer", false); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.UnitVisibility(ctx, "a")
	if err != nil || !got["backup.timer"] || len(got) != 1 {
		t.Fatalf("got %v, %v", got, err)
	}
	if err = s.ClearUnitVisibility(ctx, "a", "backup.timer"); err != nil {
		t.Fatal(err)
	}
	got, err = s.UnitVisibility(ctx, "a")
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
	other, err := s.UnitVisibility(ctx, "b")
	if err != nil || len(other) != 1 || other["backup.timer"] {
		t.Fatalf("got %v, %v", other, err)
	}
}

func TestPostgresUnitVisibilityPersists(t *testing.T) {
	dsn := postgresDSN(t)
	ctx := context.Background()
	s, err := NewPostgresStore(dsn)
	if err != nil {
		t.Fatal(err)
	}
	host := "test-unit-visibility-persist"
	t.Cleanup(func() {
		cleanup, err := NewPostgresStore(dsn)
		if err == nil {
			_, _ = cleanup.db.ExecContext(ctx, `DELETE FROM unit_visibility WHERE host_id=$1`, host)
			_ = cleanup.Close()
		}
	})
	if err = s.SetUnitVisibility(ctx, host, "backup.timer", true); err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = NewPostgresStore(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, err := s.UnitVisibility(ctx, host)
	if err != nil || !got["backup.timer"] {
		t.Fatalf("got %v, %v", got, err)
	}
	if err = s.ClearUnitVisibility(ctx, host, "backup.timer"); err != nil {
		t.Fatal(err)
	}
	got, err = s.UnitVisibility(ctx, host)
	if err != nil || len(got) != 0 {
		t.Fatalf("got %v, %v", got, err)
	}
}
