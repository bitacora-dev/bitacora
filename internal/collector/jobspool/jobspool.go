// Package jobspool imports the jobs that bitacora-run (ADR-0010) left in the
// spool directory because the agent socket was not reachable. Each file is a
// spool.Entry whose data is one schema.Job. The collector hands every valid
// job to the agent's durable outbound buffer and only then removes the file.
//
// It never executes anything and needs no privilege beyond reading and
// deleting files in its own directory (ADR-0005, ADR-0012).
package jobspool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/jobwriter"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/spool"
)

const (
	// ConfigKey is the collector.Config key that overrides DefaultDir.
	ConfigKey = "job_spool_dir"
	// DefaultDir is where bitacora-run spools jobs.
	DefaultDir = jobwriter.DefaultSpoolDir

	// RejectedDirName is the subdirectory (inside the spool directory) that
	// receives entries that can never be imported.
	RejectedDirName = "rejected"

	// MaxEntryBytes bounds how much of one file is read. A job is a few KiB.
	MaxEntryBytes = 1 << 20
	// MaxPerCycle bounds the work (and memory) of one collection.
	MaxPerCycle = 200
	// MaxRejected bounds the quarantine directory: the oldest entries are
	// dropped to make room, so it cannot grow without limit.
	MaxRejected = 100

	// maxPendingRemovals bounds the in-memory set of jobs already handed to
	// the buffer whose file could not be removed.
	maxPendingRemovals = 1024
)

// jobAppender is implemented by the agent's buffer sink. Unlike Job it
// reports whether the job reached the durable buffer, which the importer
// needs before it may delete the only other copy.
type jobAppender interface {
	AppendJob(schema.Job) error
}

// Collector imports spooled jobs.
type Collector struct {
	Dir    string
	Logf   func(format string, args ...any)
	hostID string
	// handedOff holds IDs already accepted by the buffer whose file could
	// not be removed, so a stuck file is not re-sent every cycle.
	handedOff map[string]struct{}
}

// New returns a Collector reading DefaultDir that logs through the standard
// logger (stderr, so journald) — the agent's own logger has the same sink.
func New() *Collector {
	return &Collector{Dir: DefaultDir, Logf: log.Printf, handedOff: map[string]struct{}{}}
}

func (c *Collector) Name() string                     { return "job-spool" }
func (c *Collector) Requires() []collector.Capability { return nil }
func (c *Collector) Close() error                     { return nil }

func (c *Collector) Init(_ context.Context, cfg collector.Config, host *collector.HostInfo) error {
	c.hostID = host.ID
	if v, ok := cfg[ConfigKey].(string); ok && v != "" {
		c.Dir = v
	}
	if c.handedOff == nil {
		c.handedOff = map[string]struct{}{}
	}
	if c.Logf == nil {
		c.Logf = log.Printf
	}
	return nil
}

func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	entries, err := os.ReadDir(c.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	processed := 0
	var firstErr error
	for _, de := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := de.Name()
		if !de.Type().IsRegular() || !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		if processed >= MaxPerCycle {
			break
		}
		processed++
		if err := c.importOne(filepath.Join(c.Dir, name), name, sink); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// importOne returns an error only for conditions that should be retried
// (buffer unavailable, file cannot be removed); an entry that can never be
// imported is quarantined and is not an error.
func (c *Collector) importOne(path, name string, sink collector.Sink) error {
	job, err := c.read(path)
	if err != nil {
		c.quarantine(path, name, err)
		return nil
	}

	if _, done := c.handedOff[job.ID]; !done {
		if err := handOff(sink, job); err != nil {
			return fmt.Errorf("handing job %s to the agent buffer: %w", job.ID, err)
		}
		c.remember(job.ID)
	}
	// The job is in the durable buffer. A crash before the removal below
	// re-sends it next run; the hub inserts jobs with ON CONFLICT(id) DO
	// NOTHING, so the duplicate is harmless.
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing imported job file %s: %w", name, err)
	}
	delete(c.handedOff, job.ID)
	return nil
}

func (c *Collector) remember(id string) {
	if len(c.handedOff) >= maxPendingRemovals {
		c.handedOff = map[string]struct{}{}
	}
	c.handedOff[id] = struct{}{}
}

func handOff(sink collector.Sink, job schema.Job) error {
	if a, ok := sink.(jobAppender); ok {
		return a.AppendJob(job)
	}
	if j, ok := sink.(interface{ Job(schema.Job) }); ok {
		// No acknowledgement available: the sink cannot report failure.
		j.Job(job)
		return nil
	}
	return errors.New("sink does not accept jobs")
}

// read decodes and validates one spool file. Every error it returns is
// treated as permanent, including an unreadable file (for example one root
// wrote with mode 0600): quarantining it is preferable to retrying and
// logging it every few seconds forever, and an operator can move it back.
func (c *Collector) read(path string) (schema.Job, error) {
	f, err := os.Open(path)
	if err != nil {
		return schema.Job{}, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, MaxEntryBytes+1))
	if err != nil {
		return schema.Job{}, err
	}
	if len(raw) > MaxEntryBytes {
		return schema.Job{}, fmt.Errorf("entry larger than %d bytes", MaxEntryBytes)
	}

	var entry spool.Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		return schema.Job{}, fmt.Errorf("decoding spool entry: %w", err)
	}
	if len(entry.Data) == 0 {
		return schema.Job{}, errors.New("spool entry has no data")
	}
	var job schema.Job
	if err := json.Unmarshal(entry.Data, &job); err != nil {
		return schema.Job{}, fmt.Errorf("decoding job: %w", err)
	}

	// The spool is local to this host, so the job ran here. bitacora-run may
	// have failed to read host_id (empty) or created a different one; either
	// way the job belongs to this agent's host, and storing it under another
	// ID would hide it from the host's page.
	if c.hostID != "" && job.HostID != c.hostID {
		if job.HostID != "" {
			c.Logf("job-spool: job %s carried host_id %q, using %q", job.ID, job.HostID, c.hostID)
		}
		job.HostID = c.hostID
	}
	if job.Schema == 0 {
		job.Schema = schema.CurrentSchemaVersion
	}
	if err := job.Validate(); err != nil {
		return schema.Job{}, err
	}
	return job, nil
}

// quarantine moves an unimportable entry to the rejected subdirectory and
// logs why. If even that fails the file is left in place and logged; it is
// then retried (and logged) on later cycles, which is noisy but never lossy.
func (c *Collector) quarantine(path, name string, cause error) {
	rejected := filepath.Join(c.Dir, RejectedDirName)
	if err := os.MkdirAll(rejected, 0o750); err != nil {
		c.Logf("job-spool: rejecting %s (%v): cannot create %s: %v", name, cause, rejected, err)
		return
	}
	c.pruneRejected(rejected)
	if err := os.Rename(path, filepath.Join(rejected, name)); err != nil {
		c.Logf("job-spool: rejecting %s (%v): cannot move it: %v", name, cause, err)
		return
	}
	c.Logf("job-spool: rejected %s, moved to %s: %v", name, rejected, cause)
}

// pruneRejected removes the oldest quarantined entries so that one more
// fits under MaxRejected.
func (c *Collector) pruneRejected(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) < MaxRejected {
		return
	}
	type aged struct {
		name string
		mod  int64
	}
	files := make([]aged, 0, len(entries))
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, aged{e.Name(), info.ModTime().UnixNano()})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod < files[j].mod })
	for i := 0; i < len(files)-(MaxRejected-1); i++ {
		if err := os.RemoveAll(filepath.Join(dir, files[i].name)); err != nil {
			c.Logf("job-spool: pruning %s: %v", files[i].name, err)
		}
	}
}

var _ collector.Collector = (*Collector)(nil)
