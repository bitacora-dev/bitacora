package agentbuffer

import (
	"os"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

func cpuConsumersItem(windowEnd time.Time) Item {
	inv := schema.Inventory{
		HostID: "01J8X0000000000000000000", Kind: schema.InventoryCPUConsumers,
		ReportedAt: windowEnd, Schema: schema.CurrentSchemaVersion,
		Attrs: schema.Labels{
			schema.AttrWindowStart: windowEnd.Add(-30 * time.Second).UTC().Format(time.RFC3339Nano),
			schema.AttrWindowEnd:   windowEnd.UTC().Format(time.RFC3339Nano),
		},
	}
	return Item{Priority: PriorityEvent, TS: windowEnd, Inventory: &inv}
}

func shareItem(ts time.Time) Item {
	inv := schema.Inventory{HostID: "01J8X0000000000000000000", Kind: schema.InventoryShare, ReportedAt: ts, Schema: 1}
	return Item{Priority: PriorityEvent, TS: ts, Inventory: &inv}
}

func pendingWindows(t *testing.T, b *Buffer) (windows []string, others int) {
	t.Helper()
	items, err := b.oldestItems(1 << 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range items {
		if it.Inventory != nil && it.Inventory.Kind == schema.InventoryCPUConsumers {
			windows = append(windows, it.Inventory.Attrs[schema.AttrWindowEnd])
			continue
		}
		others++
	}
	return windows, others
}

// ADR-0033 amendment 6 to ADR-0008: a measurement inventory keeps at most
// one pending snapshot per kind, and the newest replaces the older one.
// Everything else is still backfilled in full.
func TestBuffer_KeepsOnePendingMeasurementSnapshotPerKind(t *testing.T) {
	b, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		ts := base.Add(time.Duration(i) * 30 * time.Second)
		mustAppend(t, b, metricItem("h", float64(i), ts))
		mustAppend(t, b, cpuConsumersItem(ts))
		mustAppend(t, b, shareItem(ts))
	}

	windows, others := pendingWindows(t, b)
	if want := base.Add(4 * 30 * time.Second).Format(time.RFC3339Nano); len(windows) != 1 || windows[0] != want {
		t.Fatalf("pending cpu_consumers windows = %v, want only %s", windows, want)
	}
	if others != 10 {
		t.Fatalf("metrics and declarative inventories must all stay buffered: got %d, want 10", others)
	}
	if got := b.Len(); got != 11 {
		t.Fatalf("Len = %d, want 11", got)
	}
}

func TestBuffer_ReplacesMeasurementSnapshotInASealedSegment(t *testing.T) {
	b, err := Open(t.TempDir(), WithSegmentBytes(256))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()

	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	mustAppend(t, b, cpuConsumersItem(base)) // seals the first segment on its own
	for i := 0; i < 3; i++ {
		mustAppend(t, b, metricItem("h", float64(i), base.Add(time.Second)))
	}
	mustAppend(t, b, cpuConsumersItem(base.Add(30*time.Second)))

	windows, others := pendingWindows(t, b)
	if len(windows) != 1 || windows[0] != base.Add(30*time.Second).Format(time.RFC3339Nano) || others != 3 {
		t.Fatalf("windows = %v, others = %d", windows, others)
	}
}

// A crash between appending the new snapshot and removing the old one
// leaves two; reopening the buffer coalesces them.
func TestBuffer_RecoveryCoalescesMeasurementSnapshots(t *testing.T) {
	dir := t.TempDir()
	b, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	mustAppend(t, b, cpuConsumersItem(base))
	mustAppend(t, b, metricItem("h", 1, base))
	// Simulate the crash window: write a second snapshot straight to the
	// segment, bypassing Append's replacement.
	b.mu.Lock()
	b.nextSeq++
	dup := cpuConsumersItem(base.Add(30 * time.Second))
	dup.Seq = b.nextSeq
	if err := b.active.write(dup); err != nil {
		t.Fatal(err)
	}
	b.totalLen++
	b.mu.Unlock()
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}

	b, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	windows, others := pendingWindows(t, b)
	if len(windows) != 1 || windows[0] != base.Add(30*time.Second).Format(time.RFC3339Nano) || others != 1 {
		t.Fatalf("after recovery: windows = %v, others = %d", windows, others)
	}

	// And the replacement keeps working on the recovered buffer.
	mustAppend(t, b, cpuConsumersItem(base.Add(60*time.Second)))
	windows, _ = pendingWindows(t, b)
	if len(windows) != 1 || windows[0] != base.Add(60*time.Second).Format(time.RFC3339Nano) {
		t.Fatalf("after recovery and a new snapshot: windows = %v", windows)
	}
}

func TestBuffer_AckedMeasurementSnapshotIsNotRemovedTwice(t *testing.T) {
	b, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	seq := mustAppend(t, b, cpuConsumersItem(base))
	if err := b.Ack(seq); err != nil {
		t.Fatal(err)
	}
	mustAppend(t, b, cpuConsumersItem(base.Add(30*time.Second)))
	if windows, _ := pendingWindows(t, b); len(windows) != 1 {
		t.Fatalf("windows = %v", windows)
	}
}

func mustAppend(t *testing.T, b *Buffer, it Item) uint64 {
	t.Helper()
	seq, err := b.Append(it)
	if err != nil {
		t.Fatalf("append: %v", err)
	}
	return seq
}

// ADR-0033 review, point 4: replacing the pending snapshot is one append
// and one fsync. The active segment only grows by the new record; the
// superseded one is marked, never rewritten out of the segment.
func TestBuffer_SnapshotReplacementDoesNotRewriteTheActiveSegment(t *testing.T) {
	b, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	mustAppend(t, b, cpuConsumersItem(base))
	for i := 0; i < 50; i++ {
		mustAppend(t, b, metricItem("h", float64(i), base))
	}
	info, err := os.Stat(b.active.path)
	if err != nil {
		t.Fatal(err)
	}
	before := info.Size()
	mustAppend(t, b, cpuConsumersItem(base.Add(30*time.Second)))
	info, err = os.Stat(b.active.path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() <= before || int64(b.active.rawBytes) != info.Size() {
		t.Fatalf("active segment went from %d to %d bytes (rawBytes %d): it was rewritten, not appended to", before, info.Size(), b.active.rawBytes)
	}
	if windows, others := pendingWindows(t, b); len(windows) != 1 || windows[0] != base.Add(30*time.Second).Format(time.RFC3339Nano) || others != 50 {
		t.Fatalf("windows = %v, others = %d", windows, others)
	}
	if got := b.Len(); got != 51 {
		t.Fatalf("Len = %d, want 51 (the superseded snapshot does not count)", got)
	}
}

// A crash right after a replacement leaves the superseded snapshot on
// disk; reopening coalesces it, so it is never sent.
func TestBuffer_SupersededSnapshotIsNotResurrectedByACrash(t *testing.T) {
	dir := t.TempDir()
	b, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	mustAppend(t, b, cpuConsumersItem(base))
	mustAppend(t, b, metricItem("h", 1, base))
	mustAppend(t, b, cpuConsumersItem(base.Add(30*time.Second)))
	// Crash: release only the process lock, the active WAL stays unsealed
	// with both snapshots in it.
	if err := b.lockFile.Close(); err != nil {
		t.Fatal(err)
	}

	b2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer b2.Close()
	windows, others := pendingWindows(t, b2)
	if len(windows) != 1 || windows[0] != base.Add(30*time.Second).Format(time.RFC3339Nano) || others != 1 {
		t.Fatalf("after the crash: windows = %v, others = %d", windows, others)
	}
	if got := b2.Len(); got != 2 {
		t.Fatalf("Len = %d, want 2", got)
	}
}

// Sealing drops the superseded snapshot from the sealed file, and acking
// past a superseded snapshot forgets it.
func TestBuffer_SealAndAckDropSupersededSnapshots(t *testing.T) {
	b, err := Open(t.TempDir(), WithSegmentBytes(2048))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	base := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	mustAppend(t, b, cpuConsumersItem(base))
	mustAppend(t, b, cpuConsumersItem(base.Add(30*time.Second)))
	for i := 0; len(b.sealed) == 0; i++ {
		mustAppend(t, b, metricItem("h", float64(i), base))
	}
	items, err := readSealedSegment(b.sealed[0].path)
	if err != nil {
		t.Fatal(err)
	}
	snapshots := 0
	for _, it := range items {
		if it.Inventory != nil {
			snapshots++
		}
	}
	if snapshots != 1 || len(b.superseded) != 0 || b.sealed[0].count != len(items) {
		t.Fatalf("sealed segment holds %d snapshots (superseded left: %d, count %d of %d)", snapshots, len(b.superseded), b.sealed[0].count, len(items))
	}

	// A superseded snapshot in a sealed segment is skipped until acked.
	last := mustAppend(t, b, cpuConsumersItem(base.Add(60*time.Second)))
	if len(b.superseded) != 1 {
		t.Fatalf("superseded = %v, want the sealed snapshot", b.superseded)
	}
	if err := b.Ack(last); err != nil {
		t.Fatal(err)
	}
	if len(b.superseded) != 0 || b.Len() != 0 {
		t.Fatalf("after ack: superseded = %v, Len = %d", b.superseded, b.Len())
	}
}

// The age budget looks at live items only: an old superseded snapshot
// must not make the buffer discard younger metrics.
func TestBuffer_SupersededSnapshotDoesNotDriveAgeDiscards(t *testing.T) {
	b, err := Open(t.TempDir(), WithCapacity(time.Hour, 1<<30))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	now := time.Now()
	mustAppend(t, b, cpuConsumersItem(now.Add(-2*time.Hour)))
	mustAppend(t, b, metricItem("h", 1, now))
	mustAppend(t, b, cpuConsumersItem(now))
	discarded, err := b.EnforceCapacity()
	if err != nil {
		t.Fatal(err)
	}
	if len(discarded) != 0 {
		t.Fatalf("discarded %+v because of a superseded snapshot's age", discarded)
	}
}
