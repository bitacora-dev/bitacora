package unraiduserscripts

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// cursorEntry is, per script folder, the last run already handed to the
// sink (ADR-0034 section 2: "el colector guarda en su cursor la última fecha
// de inicio publicada por script"). Terminal is false while that run was
// only reported as running, so its close is still emitted, with the same ID.
type cursorEntry struct {
	Start    time.Time        `json:"start"`
	Terminal bool             `json:"terminal"`
	Status   schema.JobStatus `json:"status"`
	Finish   time.Time        `json:"finish,omitzero"`
}

type cursorFile struct {
	Version int                    `json:"version"`
	Scripts map[string]cursorEntry `json:"scripts"`
}

// loadCursor reads the cursor. A missing or corrupt file is a fresh start:
// the worst outcome is emitting the runs still in each log again, with the
// same deterministic IDs, which the hub stores once.
func loadCursor(path string) map[string]cursorEntry {
	data, err := os.ReadFile(path)
	if err != nil {
		return map[string]cursorEntry{}
	}
	var c cursorFile
	if json.Unmarshal(data, &c) != nil || c.Scripts == nil {
		return map[string]cursorEntry{}
	}
	return c.Scripts
}

// saveCursor prunes folders that no longer exist (so the file stays bounded
// by the 200 scripts) and writes the cursor atomically when it changed.
func (c *Collector) saveCursor(live map[string]bool) error {
	for folder := range c.cursor {
		if !live[folder] {
			delete(c.cursor, folder)
			c.cursorDirty = true
		}
	}
	if !c.cursorDirty {
		return nil
	}
	dir := filepath.Dir(c.cursorPath)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return fmt.Errorf("unraid user scripts cursor: creating its directory failed")
	}
	data, err := json.Marshal(cursorFile{Version: 1, Scripts: c.cursor})
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".unraid-user-scripts-*.tmp")
	if err != nil {
		return fmt.Errorf("unraid user scripts cursor: writing it failed")
	}
	name := tmp.Name()
	defer os.Remove(name) // no-op once renamed
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Chmod(0o600)
	}
	if werr == nil {
		werr = tmp.Sync()
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Rename(name, c.cursorPath)
	}
	if werr != nil {
		// The error text is reported in agent events: keep paths out of it.
		return fmt.Errorf("unraid user scripts cursor: writing it failed")
	}
	c.cursorDirty = false
	return nil
}
