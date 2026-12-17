package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
)

// preflightAccess verifies, before the hub opens any store, that the account
// it runs as can use the directories and files it depends on. It exists
// because the container image runs the hub as an unprivileged user (uid
// 10001): a volume left root-owned by an older image must produce a message
// that says what to do, not a database error half way through start-up, and
// above all must never look like "no credential here" (a silent fall back to
// first-run setup, ADR-0025).
//
// Rules:
//   - an existing credential, key or setup-token file the hub cannot read is
//     a hard error, as is a credential directory it cannot enter;
//   - the data directory (created when missing) and the directories the hub
//     itself writes under it (see hubDataDirs) must be writable, as must the
//     files in db/ and the token database; anything else found in the data
//     directory (lost+found, foreign mounts) is ignored;
//   - an unwritable credential directory is deliberately NOT checked: a hub
//     whose credential is already provisioned can still serve logins from a
//     read-only mount, and the first write that needs it reports its own
//     error. No warning is emitted for it.
func preflightAccess(dataDir string, cfg hubauth.LocalConfig) error {
	if err := preflightCredentials(cfg); err != nil {
		return err
	}
	return preflightDataDir(dataDir)
}

func preflightCredentials(cfg hubauth.LocalConfig) error {
	state, key := cfg.StatePath(), cfg.KeyStatePath()
	setup := hubauth.NewLocalStore(state, key).SetupTokenPath()
	for _, path := range []string{state, key, setup} {
		// Stat distinguishes "does not exist" from "cannot look": the latter
		// (EACCES on the parent directory) is exactly what a root-owned 0700
		// /etc/bitacora produces for an unprivileged user.
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return accessError(path, "reach", err)
		}
		if info.IsDir() {
			return fmt.Errorf("%s is a directory, expected a file", path)
		}
		file, err := os.Open(path)
		if err != nil {
			return accessError(path, "read", err)
		}
		_ = file.Close()
	}
	return nil
}

func preflightDataDir(dataDir string) error {
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		return accessError(dataDir, "create", err)
	}
	if err := requireWritableDir(dataDir); err != nil {
		return err
	}
	for _, rel := range hubDataDirs {
		path := filepath.Join(dataDir, rel)
		info, err := os.Stat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return accessError(path, "reach", err)
		}
		if !info.IsDir() {
			continue
		}
		if err := requireWritableDir(path); err != nil {
			return err
		}
	}
	if err := requireWritableFiles(filepath.Join(dataDir, "db")); err != nil {
		return err
	}
	return requireWritableFile(tokenStorePath(dataDir))
}

// hubDataDirs lists the directories under the data directory that the hub
// creates and writes, taken from newHubWithOptions: the relational store
// (db), the raw metrics tree (metrics/raw, opened under metrics) and the log
// store (logs). The token database is a file, handled separately.
var hubDataDirs = []string{"db", "metrics", filepath.Join("metrics", "raw"), "logs"}

func requireWritableFile(path string) error {
	file, err := os.OpenFile(path, os.O_RDWR, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return accessError(path, "read and write", err)
	}
	return file.Close()
}

// requireWritableDir proves write access by creating and removing a file: it
// is the only check that also covers read-only mounts and ACLs, which mode
// bits alone do not.
func requireWritableDir(dir string) error {
	probe, err := os.CreateTemp(dir, ".bitacora-preflight-*")
	if err != nil {
		return accessError(dir, "write to", err)
	}
	name := probe.Name()
	_ = probe.Close()
	if err := os.Remove(name); err != nil {
		return accessError(dir, "write to", err)
	}
	return nil
}

func requireWritableFiles(dir string) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return accessError(dir, "list", err)
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		file, err := os.OpenFile(path, os.O_RDWR, 0)
		if err != nil {
			return accessError(path, "read and write", err)
		}
		_ = file.Close()
	}
	return nil
}

// accessError names the path, the uid the hub runs as and the fix. The fix is
// the same for every cause: give the hub's account ownership of the volume.
func accessError(path, action string, cause error) error {
	return fmt.Errorf("bitacora-hub cannot %s %s as uid %d: %w (%s). "+
		"The data volumes must be owned by the account the hub runs as. In the container image the entrypoint does this by itself when the container starts as root; "+
		"if you start it with --user / runAsUser, or the volume is read-only, run once: chown -R <uid>:<gid> <volume> (for example `chown -R %d:%d %s`). "+
		"The hub refuses to start instead of falling back to first-run setup",
		action, path, os.Geteuid(), cause, describeOwner(path), os.Geteuid(), os.Getegid(), path)
}
