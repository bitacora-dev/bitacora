// Package agentbuffer implements the agent's local outbound WAL
// (ADR-0008): metrics, events and log lines are appended durably to disk
// before the agent ever tries to send them, so a hub outage — even across
// an agent or host restart — never loses what happened in the meantime.
package agentbuffer

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/oklog/ulid/v2"
	"golang.org/x/sys/unix"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// Priority controls discard order when the buffer is over capacity
// (ADR-0008): log lines go first, then raw metrics, and events are never
// discarded. Lower value = discarded first.
type Priority int

const (
	PriorityLogLine Priority = iota
	PriorityMetric
	PriorityEvent // never discarded
)

// Default capacity (ADR-0008): 2 hours or 256 MB, whichever comes first.
const (
	DefaultMaxAge       = 2 * time.Hour
	DefaultMaxBytes     = 256 << 20
	DefaultSegmentBytes = 4 << 20
)

// Item is one buffered record. Exactly one payload field is set.
// is set.
type Item struct {
	Seq       uint64            `json:"seq"`
	Priority  Priority          `json:"priority"`
	TS        time.Time         `json:"ts"`
	Metric    *schema.Metric    `json:"metric,omitempty"`
	Event     *schema.Event     `json:"event,omitempty"`
	LogLine   *schema.LogLine   `json:"log_line,omitempty"`
	Inventory *schema.Inventory `json:"inventory,omitempty"`
	Job       *schema.Job       `json:"job,omitempty"`
}

// Buffer is the on-disk WAL. Safe for concurrent use.
type Buffer struct {
	dir          string
	segmentBytes int
	maxAge       time.Duration
	maxBytes     int64

	mu       sync.Mutex
	lockFile *os.File
	nextSeq  uint64
	active   *segmentWriter
	sealed   []sealedSegment // oldest first
	totalLen int             // count of unacked items across all segments, for quick empty checks

	// pendingMeasurement is the sequence of the one buffered snapshot of
	// each measurement inventory kind (ADR-0033, amendment 6 to ADR-0008).
	// A new snapshot of the same kind replaces it.
	pendingMeasurement map[schema.InventoryKind]uint64
	// superseded holds the sequences of measurement snapshots a newer one
	// of the same kind replaced while they were still buffered. They stay
	// on disk, are skipped by every read, and are dropped for good when
	// their segment is sealed or acknowledged; Open coalesces them after a
	// crash. Marking instead of rewriting keeps a snapshot Append at one
	// write and one fsync, however full the active segment is.
	superseded map[uint64]struct{}
}

type sealedSegment struct {
	path     string // absolute path to the .wal.zst file
	minSeq   uint64
	maxSeq   uint64
	count    int
	byteSize int64 // compressed size on disk
}

// Option configures a Buffer.
type Option func(*Buffer)

// WithSegmentBytes overrides the 4 MB default segment rotation size.
func WithSegmentBytes(n int) Option { return func(b *Buffer) { b.segmentBytes = n } }

// WithCapacity overrides the default 2h/256MB capacity.
func WithCapacity(maxAge time.Duration, maxBytes int64) Option {
	return func(b *Buffer) { b.maxAge = maxAge; b.maxBytes = maxBytes }
}

// Open opens (creating if needed) a Buffer at dir, recovering any segments
// left over from a previous run — including an unclean shutdown, which is
// exactly the case ADR-0008 requires this to survive.
func Open(dir string, opts ...Option) (*Buffer, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("creating buffer dir %s: %w", dir, err)
	}
	lockFile, err := lockSpool(dir)
	if err != nil {
		return nil, err
	}

	b := &Buffer{
		dir:          dir,
		lockFile:     lockFile,
		segmentBytes: DefaultSegmentBytes,
		maxAge:       DefaultMaxAge,
		maxBytes:     DefaultMaxBytes,
	}
	for _, opt := range opts {
		opt(b)
	}

	if err := b.recover(); err != nil {
		_ = b.closeLock()
		return nil, fmt.Errorf("recovering buffer at %s: %w", dir, err)
	}
	if err := b.coalesceMeasurementsLocked(); err != nil {
		_ = b.closeLock()
		return nil, fmt.Errorf("coalescing measurement snapshots at %s: %w", dir, err)
	}
	return b, nil
}

// Close seals the active segment (if any) so nothing is lost, without
// requiring a clean shutdown to matter — recover() would reconstruct an
// unsealed segment just as well, but sealing on Close keeps the directory
// tidy in the common case.
func (b *Buffer) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()

	var closeErr error
	if b.active == nil {
		return b.closeLock()
	}
	seg, err := b.sealActiveLocked()
	if err != nil {
		closeErr = err
	} else {
		b.sealed = append(b.sealed, seg)
		b.active = nil
	}
	if err := b.closeLock(); err != nil && closeErr == nil {
		closeErr = err
	}
	return closeErr
}

func lockSpool(dir string) (*os.File, error) {
	lockPath := filepath.Join(dir, ".bitacora-agent.lock")
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o640)
	if err != nil {
		return nil, fmt.Errorf("opening outbound buffer lock %s: %w", lockPath, err)
	}
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lockFile.Close()
		if err == unix.EWOULDBLOCK || err == unix.EAGAIN {
			return nil, fmt.Errorf("outbound buffer at %s is already in use by another bitacora-agent instance", dir)
		}
		return nil, fmt.Errorf("locking outbound buffer at %s: %w", dir, err)
	}
	return lockFile, nil
}

func (b *Buffer) closeLock() error {
	if b.lockFile == nil {
		return nil
	}
	if err := unix.Flock(int(b.lockFile.Fd()), unix.LOCK_UN); err != nil {
		return fmt.Errorf("unlocking outbound buffer at %s: %w", b.dir, err)
	}
	if err := b.lockFile.Close(); err != nil {
		return fmt.Errorf("closing outbound buffer lock at %s: %w", b.dir, err)
	}
	b.lockFile = nil
	return nil
}

// Append durably writes item to the WAL, assigning it the next sequence
// number, and returns that sequence. It fsyncs before returning: a crash
// immediately after Append returns must not lose the item.
//
// A measurement inventory (schema.InventoryKind.IsMeasurement) replaces the
// pending snapshot of its kind instead of queuing behind it: after a long
// outage only the newest one is worth sending (ADR-0033, amendment 6 to
// ADR-0008). The new snapshot is written and fsynced like any item; the
// old one is only marked superseded in memory, so a crash leaves both on
// disk and Open coalesces them.
func (b *Buffer) Append(item Item) (uint64, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.nextSeq++
	item.Seq = b.nextSeq

	if b.active == nil {
		w, err := newSegmentWriter(b.dir)
		if err != nil {
			return 0, err
		}
		b.active = w
	}

	if err := b.active.write(item); err != nil {
		return 0, err
	}
	b.totalLen++
	b.replaceMeasurementLocked(item)

	if b.active.rawBytes >= b.segmentBytes {
		seg, err := b.sealActiveLocked()
		if err != nil {
			return 0, err
		}
		b.sealed = append(b.sealed, seg)
		b.active = nil
	}
	return item.Seq, nil
}

// sealActiveLocked seals the active segment without the snapshots marked
// superseded: sealing rewrites the whole segment anyway, so dropping them
// costs nothing there.
func (b *Buffer) sealActiveLocked() (sealedSegment, error) {
	if len(b.superseded) > 0 {
		kept := b.active.items[:0]
		for _, it := range b.active.items {
			if _, ok := b.superseded[it.Seq]; ok {
				delete(b.superseded, it.Seq)
				b.totalLen--
				continue
			}
			kept = append(kept, it)
		}
		b.active.items = kept
	}
	return b.active.seal()
}

// isSupersededLocked reports whether seq is a snapshot a newer one of the
// same measurement kind replaced: reads skip it.
func (b *Buffer) isSupersededLocked(seq uint64) bool {
	_, ok := b.superseded[seq]
	return ok
}

// replaceMeasurementLocked records item as the pending snapshot of its
// measurement kind and marks the one it supersedes, if still buffered.
func (b *Buffer) replaceMeasurementLocked(item Item) {
	if item.Inventory == nil || !item.Inventory.Kind.IsMeasurement() {
		return
	}
	if b.pendingMeasurement == nil {
		b.pendingMeasurement = make(map[schema.InventoryKind]uint64)
	}
	kind := item.Inventory.Kind
	prev, ok := b.pendingMeasurement[kind]
	b.pendingMeasurement[kind] = item.Seq
	if !ok || prev == item.Seq || !b.holdsSeqLocked(prev) {
		return
	}
	if b.superseded == nil {
		b.superseded = make(map[uint64]struct{})
	}
	b.superseded[prev] = struct{}{}
}

// holdsSeqLocked reports whether seq can still be in the buffer: within
// the range of some segment. A false positive only costs removeItemLocked
// a segment scan.
func (b *Buffer) holdsSeqLocked(seq uint64) bool {
	if b.active != nil {
		for _, it := range b.active.items {
			if it.Seq == seq {
				return true
			}
		}
	}
	for _, seg := range b.sealed {
		if seq >= seg.minSeq && seq <= seg.maxSeq {
			return true
		}
	}
	return false
}

// coalesceMeasurementsLocked runs once at Open: it keeps the newest
// buffered snapshot of each measurement kind and removes the rest, so a
// crash between Append's write and its removal, or a buffer written by an
// agent that predates the rule, still leaves one pending snapshot per kind.
func (b *Buffer) coalesceMeasurementsLocked() error {
	seen := make(map[schema.InventoryKind][]uint64)
	visit := func(items []Item) {
		for _, it := range items {
			if it.Inventory != nil && it.Inventory.Kind.IsMeasurement() {
				seen[it.Inventory.Kind] = append(seen[it.Inventory.Kind], it.Seq)
			}
		}
	}
	for _, seg := range b.sealed {
		items, err := readSealedSegment(seg.path)
		if err != nil {
			return err
		}
		visit(items)
	}
	if b.active != nil {
		visit(b.active.items)
	}
	for kind, seqs := range seen {
		newest := seqs[len(seqs)-1]
		for _, seq := range seqs[:len(seqs)-1] {
			if err := b.removeItemLocked(seq); err != nil {
				return err
			}
		}
		if b.pendingMeasurement == nil {
			b.pendingMeasurement = make(map[schema.InventoryKind]uint64)
		}
		b.pendingMeasurement[kind] = newest
	}
	return nil
}

// Len returns how many unacknowledged items are currently buffered.
func (b *Buffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.totalLen - len(b.superseded)
}

// segmentPaths returns every segment file (sealed, in order, then the
// active one if present) — used by recovery and by iteration for backfill.
func (b *Buffer) segmentFiles() []string {
	var paths []string
	for _, s := range b.sealed {
		paths = append(paths, s.path)
	}
	if b.active != nil {
		paths = append(paths, b.active.path)
	}
	return paths
}

func (b *Buffer) recover() error {
	entries, err := os.ReadDir(b.dir)
	if err != nil {
		return err
	}

	var sealedPaths, activePaths []string
	for _, e := range entries {
		name := e.Name()
		switch {
		case strings.HasSuffix(name, ".wal.zst"):
			sealedPaths = append(sealedPaths, filepath.Join(b.dir, name))
		case strings.HasSuffix(name, ".wal"):
			activePaths = append(activePaths, filepath.Join(b.dir, name))
		}
	}
	sort.Strings(sealedPaths) // ULID names sort chronologically
	sort.Strings(activePaths)

	for _, p := range sealedPaths {
		seg, err := inspectSealedSegment(p)
		if err != nil {
			return fmt.Errorf("inspecting sealed segment %s: %w", p, err)
		}
		b.sealed = append(b.sealed, seg)
		b.totalLen += seg.count
		if seg.maxSeq > b.nextSeq {
			b.nextSeq = seg.maxSeq
		}
	}

	// An unsealed .wal file left over from an unclean shutdown: seal it
	// now so it's treated uniformly with everything else, instead of
	// leaving crash recovery as a special code path elsewhere.
	for _, p := range activePaths {
		seg, err := sealOrphanedActiveSegment(p)
		if err != nil {
			return fmt.Errorf("sealing orphaned segment %s: %w", p, err)
		}
		if seg.count == 0 {
			continue
		}
		b.sealed = append(b.sealed, seg)
		b.totalLen += seg.count
		if seg.maxSeq > b.nextSeq {
			b.nextSeq = seg.maxSeq
		}
	}

	return nil
}

func inspectSealedSegment(path string) (sealedSegment, error) {
	items, err := readSealedSegment(path)
	if err != nil {
		return sealedSegment{}, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return sealedSegment{}, err
	}
	seg := sealedSegment{path: path, count: len(items), byteSize: info.Size()}
	if len(items) > 0 {
		seg.minSeq = items[0].Seq
		seg.maxSeq = items[len(items)-1].Seq
	}
	return seg, nil
}

func readSealedSegment(path string) ([]Item, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	dec, err := zstd.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer dec.Close()

	var items []Item
	scanner := bufio.NewScanner(dec)
	scanner.Buffer(make([]byte, 0, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		var it Item
		if err := json.Unmarshal(line, &it); err != nil {
			return nil, fmt.Errorf("parsing segment record: %w", err)
		}
		items = append(items, it)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

func sealOrphanedActiveSegment(path string) (sealedSegment, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return sealedSegment{}, err
	}

	var items []Item
	for _, line := range strings.Split(string(raw), "\n") {
		if line == "" {
			continue
		}
		var it Item
		if err := json.Unmarshal([]byte(line), &it); err != nil {
			// A record can be truncated if the process died mid-write.
			// Stop here rather than fail recovery over the last, partial
			// record — everything before it is still durable.
			break
		}
		items = append(items, it)
	}

	sealedPath := strings.TrimSuffix(path, ".wal") + ".wal.zst"
	if err := writeSealedSegment(sealedPath, items); err != nil {
		return sealedSegment{}, err
	}
	if err := os.Remove(path); err != nil {
		return sealedSegment{}, err
	}

	seg := sealedSegment{path: sealedPath, count: len(items)}
	if len(items) > 0 {
		seg.minSeq = items[0].Seq
		seg.maxSeq = items[len(items)-1].Seq
	}
	if info, err := os.Stat(sealedPath); err == nil {
		seg.byteSize = info.Size()
	}
	return seg, nil
}

func writeSealedSegment(path string, items []Item) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()

	enc, err := zstd.NewWriter(tmp)
	if err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	for _, it := range items {
		line, err := json.Marshal(it)
		if err != nil {
			enc.Close()
			tmp.Close()
			os.Remove(tmpPath)
			return err
		}
		if _, err := enc.Write(append(line, '\n')); err != nil {
			enc.Close()
			tmp.Close()
			os.Remove(tmpPath)
			return err
		}
	}
	if err := enc.Close(); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, path)
}

func newULIDName(suffix string) string {
	return ulid.Make().String() + suffix
}
