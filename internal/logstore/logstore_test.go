package logstore

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func sampleLine(hostID, source, message string, ts time.Time) schema.LogLine {
	return schema.LogLine{
		TS:              ts,
		HostID:          hostID,
		Source:          source,
		UnitOrContainer: "bitacora-agent.service",
		Level:           "info",
		Message:         message,
	}
}

func TestStore_AppendBelowThresholdBuffersWithoutFlushing(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir, WithLimits(DefaultMaxBytes, DefaultMaxAge))

	meta, err := s.Append(sampleLine("host-a", "journald", "hello", time.Now()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if meta != nil {
		t.Fatalf("expected no flush yet, got %+v", meta)
	}
}

func TestStore_AppendFlushesOnSizeThreshold(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir, WithLimits(10, DefaultMaxAge)) // 10 bytes: one short line trips it

	meta, err := s.Append(sampleLine("host-a", "journald", "a message over ten bytes", time.Now()))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if meta == nil {
		t.Fatal("expected a flush once the size threshold is crossed")
	}
	if meta.NLines != 1 || meta.HostID != "host-a" || meta.Source != "journald" {
		t.Fatalf("unexpected meta: %+v", meta)
	}

	if _, err := os.Stat(filepath.Join(dir, meta.Path)); err != nil {
		t.Fatalf("expected the block file to exist at %s: %v", meta.Path, err)
	}
}

func TestStore_AppendFlushesOnAgeThreshold(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 8, 25, 0, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }

	s := NewStore(dir, WithLimits(DefaultMaxBytes, time.Minute), WithClock(clock))

	if _, err := s.Append(sampleLine("host-a", "journald", "first", now)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	now = now.Add(2 * time.Minute) // past the 1-minute age threshold
	meta, err := s.Append(sampleLine("host-a", "journald", "second", now))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if meta == nil {
		t.Fatal("expected a flush once the age threshold is crossed")
	}
	if meta.NLines != 2 {
		t.Fatalf("expected both lines in the flushed block, got %d", meta.NLines)
	}
}

func TestStore_FlushRoundTripsThroughCompression(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)

	ts := time.Date(2026, 8, 25, 1, 5, 12, 0, time.UTC)
	if _, err := s.Append(sampleLine("host-a", "journald", "line one", ts)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := s.Append(sampleLine("host-a", "journald", "line two", ts.Add(time.Second))); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	meta, err := s.Flush("host-a", "journald")
	if err != nil {
		t.Fatalf("unexpected error flushing: %v", err)
	}
	if meta == nil {
		t.Fatal("expected a block from Flush")
	}
	if meta.NLines != 2 {
		t.Fatalf("expected 2 lines, got %d", meta.NLines)
	}
	if !meta.TSMin.Equal(ts) {
		t.Fatalf("expected ts_min %v, got %v", ts, meta.TSMin)
	}
	if meta.LevelsBitmap&levelBit["info"] == 0 {
		t.Fatalf("expected the info bit set in the levels bitmap, got %b", meta.LevelsBitmap)
	}

	raw, err := DecompressBlock(filepath.Join(dir, meta.Path))
	if err != nil {
		t.Fatalf("unexpected error decompressing block: %v", err)
	}
	got := string(raw)
	if !strings.Contains(got, "line one") || !strings.Contains(got, "line two") {
		t.Fatalf("decompressed block doesn't contain both lines: %q", got)
	}
}

func TestStore_FlushWithNothingBufferedIsNoOp(t *testing.T) {
	s := NewStore(t.TempDir())
	meta, err := s.Flush("host-a", "journald")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if meta != nil {
		t.Fatalf("expected nil for an empty buffer, got %+v", meta)
	}
}

func TestStore_FlushAllFlushesEverySource(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	ts := time.Now()

	if _, err := s.Append(sampleLine("host-a", "journald", "a", ts)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := s.Append(sampleLine("host-a", "docker", "b", ts)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	metas, err := s.FlushAll()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(metas) != 2 {
		t.Fatalf("expected 2 blocks (journald + docker), got %d", len(metas))
	}
}

func TestStore_AppendRejectsInvalidLine(t *testing.T) {
	s := NewStore(t.TempDir())
	invalid := schema.LogLine{Message: "no host_id, no source, no ts"}
	if _, err := s.Append(invalid); err == nil {
		t.Fatal("expected an invalid log line to be rejected")
	}
}

func TestStore_QueryFiltersDurableBlocksAndPaginates(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	ts := time.Date(2026, 8, 25, 1, 0, 0, 0, time.UTC)
	for _, line := range []schema.LogLine{
		sampleLine("host-a", "journald", "first matching line", ts),
		sampleLine("host-a", "journald", "second matching line", ts.Add(time.Second)),
		sampleLine("host-a", "docker", "matching but another source", ts.Add(2*time.Second)),
	} {
		if _, err := s.Append(line); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Flush("host-a", "journald"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Flush("host-a", "docker"); err != nil {
		t.Fatal(err)
	}
	page, err := s.Query(context.Background(), Query{HostID: "host-a", From: ts.Add(-time.Minute), To: ts.Add(time.Minute), Source: "journald", Text: "matching", Limit: 1, Offset: 1})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 || len(page.Entries) != 1 || page.Entries[0].Message != "second matching line" {
		t.Fatalf("unexpected page: %+v", page)
	}
}

func TestStore_QueryReachesTheExactBlockAndLineALogRefNames(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	ts := time.Date(2026, 8, 25, 1, 0, 0, 0, time.UTC)
	if _, err := s.Append(sampleLine("host-a", "journald", "unrelated line", ts)); err != nil {
		t.Fatal(err)
	}
	unrelated, err := s.Flush("host-a", "journald")
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range []string{"segfault preamble", "kernel: general protection fault"} {
		if _, err := s.Append(sampleLine("host-a", "journald", message, ts.Add(time.Second))); err != nil {
			t.Fatal(err)
		}
	}
	referenced, err := s.Flush("host-a", "journald")
	if err != nil {
		t.Fatal(err)
	}

	page, err := s.Query(context.Background(), Query{HostID: "host-a", From: ts.Add(-time.Minute), To: ts.Add(time.Minute), BlockID: referenced.BlockID, Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 {
		t.Fatalf("expected only the referenced block's lines, got %d", page.Total)
	}
	// schema.LogRef{BlockID: referenced.BlockID, Line: 1} must resolve to an
	// entry the dashboard can identify without a second lookup.
	want := referenced.BlockID + ":1"
	if page.Entries[1].ID != want {
		t.Fatalf("expected entry id %q, got %q", want, page.Entries[1].ID)
	}
	if page.Entries[1].Message != "kernel: general protection fault" {
		t.Fatalf("unexpected referenced line: %q", page.Entries[1].Message)
	}
	for _, entry := range page.Entries {
		if strings.HasPrefix(entry.ID, unrelated.BlockID+":") {
			t.Fatalf("block filter leaked another block's line: %q", entry.ID)
		}
	}
}

func TestStore_QueryWithoutABlockFilterStillReadsEveryCandidate(t *testing.T) {
	dir := t.TempDir()
	s := NewStore(dir)
	ts := time.Date(2026, 8, 25, 1, 0, 0, 0, time.UTC)
	if _, err := s.Append(sampleLine("host-a", "journald", "first block", ts)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Flush("host-a", "journald"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Append(sampleLine("host-a", "journald", "second block", ts.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Flush("host-a", "journald"); err != nil {
		t.Fatal(err)
	}

	page, err := s.Query(context.Background(), Query{HostID: "host-a", From: ts.Add(-time.Minute), To: ts.Add(time.Minute), Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	if page.Total != 2 {
		t.Fatalf("expected both blocks without a block filter, got %d", page.Total)
	}
}

// A host_id comes from the agent: it must never steer the block outside the
// store root, whichever entry point is used.
func TestStore_RejectsHostIDsThatEscapeTheStoreRoot(t *testing.T) {
	ts := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, hostID := range []string{"../escape", "../../escape", "a/b", `a\b`, "..", ".", "/abs"} {
		root := t.TempDir()
		base := filepath.Join(root, "logs")
		s := NewStore(base, WithLimits(1, DefaultMaxAge))

		if _, err := s.Append(sampleLine(hostID, "journald", "x", ts)); err == nil {
			t.Errorf("Append(%q): expected an error", hostID)
		}
		if _, err := s.writeBlock(hostID, "journald", []schema.LogLine{sampleLine(hostID, "journald", "x", ts)}); err == nil {
			t.Errorf("writeBlock(%q): expected an error", hostID)
		}
		if _, err := s.Query(context.Background(), Query{HostID: hostID, From: ts.Add(-time.Hour), To: ts.Add(time.Hour), Limit: 10}); err == nil {
			t.Errorf("Query(%q): expected an error", hostID)
		}

		// Nothing may have been created outside (or even inside) the root.
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			if e.Name() != "logs" {
				t.Errorf("host_id %q created %q outside the store root", hostID, e.Name())
			}
		}
	}
}
