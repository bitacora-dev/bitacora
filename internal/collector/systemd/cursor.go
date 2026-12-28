package systemd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// DefaultCursorPath is where the collector remembers, per timer-triggered
// service, the last invocation it already turned into a Job. It lives under
// /var/lib/bitacora, the only writable path the agent unit grants (ADR-0012,
// ADR-0005), beside the operations collector's cursor.
const DefaultCursorPath = "/var/lib/bitacora/cursors/systemd-jobs.json"

// maxCursorEntries bounds the file. One entry per timer-triggered service;
// a real host has a few dozen. Entries for services no longer seen are pruned
// every cycle, so this only matters for a pathological host.
const maxCursorEntries = 4096

// cursor maps a service unit name to the InvocationID last emitted as a Job.
type cursor struct {
	Version     int               `json:"version"`
	Invocations map[string]string `json:"invocations"`
}

// loadCursor reads the cursor. A missing file is a fresh start. A corrupt one
// is treated the same way: the worst outcome is re-emitting each service's
// latest finished invocation once, and its Job ID is deterministic, so the
// hub's insert-if-absent stores it a single time anyway.
func loadCursor(path string) (map[string]string, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading systemd job cursor: %w", err)
	}
	var c cursor
	if json.Unmarshal(data, &c) != nil || c.Invocations == nil {
		return map[string]string{}, nil
	}
	return c.Invocations, nil
}

// saveCursor writes the cursor atomically (temp file + rename in the same
// directory), so a crash mid-write never leaves a truncated file behind.
func saveCursor(path string, invocations map[string]string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("creating cursor directory: %w", err)
	}
	data, err := json.Marshal(cursor{Version: 1, Invocations: invocations})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".systemd-jobs-*.tmp")
	if err != nil {
		return fmt.Errorf("writing systemd job cursor: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("writing systemd job cursor: %w", err)
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fmt.Errorf("writing systemd job cursor: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("writing systemd job cursor: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing systemd job cursor: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("writing systemd job cursor: %w", err)
	}
	return nil
}
