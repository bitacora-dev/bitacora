package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
)

// These tests rely on file modes being enforced, which root bypasses.
func skipIfRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission checks are bypassed for root")
	}
}

func preflightFixture(t *testing.T) (dataDir string, cfg hubauth.LocalConfig) {
	t.Helper()
	root := t.TempDir()
	dataDir = filepath.Join(root, "data")
	etc := filepath.Join(root, "etc")
	for _, dir := range []string{dataDir, etc} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return dataDir, hubauth.LocalConfig{
		Path:    filepath.Join(etc, "local-auth.json"),
		KeyPath: filepath.Join(etc, "local-auth.key"),
	}
}

func writeFile(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, []byte("{}"), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
}

func TestPreflightAccessAcceptsAFreshInstallation(t *testing.T) {
	dataDir, cfg := preflightFixture(t)
	if err := preflightAccess(dataDir, cfg); err != nil {
		t.Fatalf("fresh installation: %v", err)
	}
}

func TestPreflightAccessAcceptsReadableCredentialAndWritableData(t *testing.T) {
	dataDir, cfg := preflightFixture(t)
	writeFile(t, cfg.Path, 0o600)
	writeFile(t, cfg.KeyPath, 0o600)
	if err := os.MkdirAll(filepath.Join(dataDir, "db"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := preflightAccess(dataDir, cfg); err != nil {
		t.Fatalf("healthy installation: %v", err)
	}
}

func TestPreflightAccessRejectsUnreadableCredentialFile(t *testing.T) {
	skipIfRoot(t)
	dataDir, cfg := preflightFixture(t)
	writeFile(t, cfg.Path, 0o000)
	writeFile(t, cfg.KeyPath, 0o600)
	err := preflightAccess(dataDir, cfg)
	if err == nil {
		t.Fatal("an existing but unreadable credential file must be a hard error")
	}
	assertActionable(t, err, cfg.Path)
}

func TestPreflightAccessRejectsCredentialInUnreadableDirectory(t *testing.T) {
	skipIfRoot(t)
	dataDir, cfg := preflightFixture(t)
	writeFile(t, cfg.Path, 0o600)
	writeFile(t, cfg.KeyPath, 0o600)
	dir := filepath.Dir(cfg.Path)
	if err := os.Chmod(dir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	// Without this check Stat fails with EACCES, which must never be read as
	// "no credential here, start first-run setup".
	err := preflightAccess(dataDir, cfg)
	if err == nil {
		t.Fatal("a credential directory the hub cannot enter must be a hard error")
	}
	assertActionable(t, err, dir)
}

func TestPreflightAccessRejectsUnreadableSetupTokenFile(t *testing.T) {
	skipIfRoot(t)
	dataDir, cfg := preflightFixture(t)
	token := hubauth.NewLocalStore(cfg.Path, cfg.KeyPath).SetupTokenPath()
	writeFile(t, token, 0o000)
	err := preflightAccess(dataDir, cfg)
	if err == nil {
		t.Fatal("an unreadable setup token file must be a hard error")
	}
	assertActionable(t, err, token)
}

func TestPreflightAccessRejectsUnwritableDataDirectory(t *testing.T) {
	skipIfRoot(t)
	dataDir, cfg := preflightFixture(t)
	if err := os.Chmod(dataDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dataDir, 0o700) })
	err := preflightAccess(dataDir, cfg)
	if err == nil {
		t.Fatal("an unwritable data directory must be a hard error")
	}
	assertActionable(t, err, dataDir)
}

func TestPreflightAccessRejectsUnwritableExistingSubdirectory(t *testing.T) {
	skipIfRoot(t)
	dataDir, cfg := preflightFixture(t)
	metrics := filepath.Join(dataDir, "metrics")
	if err := os.Mkdir(metrics, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(metrics, 0o700) })
	err := preflightAccess(dataDir, cfg)
	if err == nil {
		t.Fatal("a half-migrated data tree (unwritable subdirectory) must be a hard error")
	}
	assertActionable(t, err, metrics)
}

func TestPreflightAccessIgnoresUnrelatedUnwritableDirectories(t *testing.T) {
	skipIfRoot(t)
	dataDir, cfg := preflightFixture(t)
	// A dedicated ext4 data disk has a root-owned lost+found; operators also
	// mount or drop other things here. None of it is the hub's business.
	for _, name := range []string{"lost+found", "foreign"} {
		dir := filepath.Join(dataDir, name)
		if err := os.Mkdir(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	}
	if err := preflightAccess(dataDir, cfg); err != nil {
		t.Fatalf("unrelated unwritable directories must not block start-up: %v", err)
	}
}

func TestPreflightAccessRejectsUnwritableHubOwnedDirectories(t *testing.T) {
	skipIfRoot(t)
	for _, rel := range []string{"db", "metrics", filepath.Join("metrics", "raw"), "logs"} {
		t.Run(rel, func(t *testing.T) {
			dataDir, cfg := preflightFixture(t)
			dir := filepath.Join(dataDir, rel)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, 0o500); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
			err := preflightAccess(dataDir, cfg)
			if err == nil {
				t.Fatalf("unwritable %s must be a hard error", rel)
			}
			assertActionable(t, err, dir)
		})
	}
}

func TestPreflightAccessRejectsUnwritableTokenDatabase(t *testing.T) {
	skipIfRoot(t)
	dataDir, cfg := preflightFixture(t)
	file := tokenStorePath(dataDir)
	writeFile(t, file, 0o400)
	err := preflightAccess(dataDir, cfg)
	if err == nil {
		t.Fatal("a token database the hub cannot write must be a hard error")
	}
	assertActionable(t, err, file)
}

func TestPreflightAccessRejectsUnwritableDatabaseFile(t *testing.T) {
	skipIfRoot(t)
	dataDir, cfg := preflightFixture(t)
	db := filepath.Join(dataDir, "db")
	if err := os.Mkdir(db, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(db, "hub.sqlite")
	writeFile(t, file, 0o400)
	err := preflightAccess(dataDir, cfg)
	if err == nil {
		t.Fatal("a database file the hub cannot write must be a hard error")
	}
	assertActionable(t, err, file)
}

func TestPreflightAccessCreatesMissingDataDirectory(t *testing.T) {
	dataDir, cfg := preflightFixture(t)
	missing := filepath.Join(dataDir, "nested", "hub")
	if err := preflightAccess(missing, cfg); err != nil {
		t.Fatalf("a data directory that does not exist yet must be created: %v", err)
	}
	if _, err := os.Stat(missing); err != nil {
		t.Fatalf("data directory was not created: %v", err)
	}
}

// assertActionable checks the contract of the message: it names the path, the
// uid the hub runs as, and how to fix it.
func assertActionable(t *testing.T, err error, path string) {
	t.Helper()
	msg := err.Error()
	for _, want := range []string{path, fmt.Sprintf("uid %d", os.Geteuid()), "chown"} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not mention %q", msg, want)
		}
	}
}
