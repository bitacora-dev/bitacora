// SPDX-License-Identifier: Apache-2.0

package schema

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadOrCreateHostID_CreatesAndPersists(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host_id")

	id, err := LoadOrCreateHostID(path)
	if err != nil {
		t.Fatalf("unexpected error creating host_id: %v", err)
	}
	if id == "" {
		t.Fatal("expected a non-empty host_id")
	}
	if len(id) != 26 { // ULID string length
		t.Fatalf("expected a 26-char ULID, got %q (%d chars)", id, len(id))
	}
}

func TestLoadOrCreateHostID_IsStableAcrossCalls(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "host_id")

	first, err := LoadOrCreateHostID(path)
	if err != nil {
		t.Fatalf("unexpected error on first call: %v", err)
	}

	second, err := LoadOrCreateHostID(path)
	if err != nil {
		t.Fatalf("unexpected error on second call: %v", err)
	}

	if first != second {
		t.Fatalf("expected the same host_id across calls, got %q then %q", first, second)
	}
}

func TestLoadOrCreateHostID_CreatesParentDirectory(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "nested", "var", "lib", "bitacora", "host_id")

	if _, err := LoadOrCreateHostID(path); err != nil {
		t.Fatalf("expected parent directories to be created, got %v", err)
	}
}

func TestValidateHostID(t *testing.T) {
	valid := []string{"01JABCDEFGHJKMNPQRSTVWXYZ0", "host-a", "my_host.example", "a"}
	for _, id := range valid {
		if err := ValidateHostID(id); err != nil {
			t.Errorf("ValidateHostID(%q) = %v, want nil", id, err)
		}
	}
	invalid := []string{"", ".", "..", ".hidden", "../x", "a/b", `a\b`, "/abs", "a b", "a\x00b", "a\nb", "ñandú", strings.Repeat("a", 65)}
	for _, id := range invalid {
		if err := ValidateHostID(id); err == nil {
			t.Errorf("ValidateHostID(%q) = nil, want error", id)
		}
	}
}

func TestLogLineValidateRejectsPathLikeHostID(t *testing.T) {
	l := LogLine{HostID: "../../etc", Source: "journald", TS: time.Now()}
	if err := l.Validate(); err == nil {
		t.Fatal("expected a path-like host_id to be rejected")
	}
}
