// Package scheduledjobs publishes the operator's scheduled-job declaration
// as the scheduled_job Inventory kind (ADR-0030). It only reads one file: it
// never executes anything, reads no scheduler and needs no privilege.
package scheduledjobs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"sort"
	"time"

	"github.com/oklog/ulid/v2"
	"gopkg.in/yaml.v3"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schedule"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

const (
	// DefaultPath is where the operator declares the jobs to watch.
	DefaultPath = "/etc/bitacora/scheduled-jobs.yaml"
	// ConfigKey is the collector.Config key that overrides DefaultPath.
	ConfigKey = "scheduled_jobs_file"

	// maxFileBytes and maxJobs bound what a malformed or hostile file can
	// make the agent hold (ADR-0024). Both are far above any real use.
	maxFileBytes = 64 << 10
	maxJobs      = 200
	maxNameLen   = 128
)

// Collector emits the scheduled_job inventory.
type Collector struct {
	path   string
	hostID string

	// invalidReason is the diagnostic currently reported to the timeline;
	// empty while the declaration is absent or valid. It makes the event a
	// transition instead of one line per cycle.
	invalidReason string
}

// New returns a collector with production defaults.
func New() *Collector { return &Collector{} }

// Name implements collector.Collector.
func (c *Collector) Name() string { return "scheduledjobs" }

// Requires implements collector.Collector.
func (c *Collector) Requires() []collector.Capability { return nil }

// Init implements collector.Collector.
func (c *Collector) Init(_ context.Context, cfg collector.Config, host *collector.HostInfo) error {
	c.path = DefaultPath
	if v, ok := cfg[ConfigKey].(string); ok && v != "" {
		c.path = v
	}
	if host != nil {
		c.hostID = host.ID
	}
	return nil
}

// Collect implements collector.Collector.
//
// Absent, unreadable and invalid declarations all publish nothing: the hub
// replaces the (host, kind) snapshot wholesale on every upsert, so an empty
// or partial list would erase the last valid declaration. The last valid one
// stays in the hub and a diagnostic event tells the operator why it is not
// being refreshed. It never returns an error for these cases, because that
// would put the collector into backoff and delay the recovery.
func (c *Collector) Collect(ctx context.Context, sink collector.Sink) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	decls, err := Load(c.path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		c.note(sink, "")
		return nil
	case err != nil:
		c.note(sink, err.Error())
		return nil
	}
	c.note(sink, "")

	items := make([]schema.InventoryItem, 0, len(decls))
	for _, d := range decls {
		items = append(items, d.Item())
	}
	sink.Inventory(schema.Inventory{
		HostID:     c.hostID,
		Kind:       schema.InventoryScheduledJob,
		ReportedAt: time.Now().UTC(),
		Schema:     schema.CurrentSchemaVersion,
		Items:      items,
	})
	return nil
}

// Close implements collector.Collector.
func (c *Collector) Close() error { return nil }

// note emits one event when the declaration turns invalid (or its problem
// changes) and one when it is valid or absent again.
func (c *Collector) note(sink collector.Sink, reason string) {
	if reason == c.invalidReason {
		return
	}
	c.invalidReason = reason
	event := collector.Event{
		ID:     ulid.Make().String(),
		TS:     time.Now().UTC(),
		HostID: c.hostID,
		Source: "agent",
		Type:   "scheduled_jobs.declaration",
		Schema: schema.CurrentSchemaVersion,
	}
	if reason != "" {
		event.Severity = schema.SeverityWarn
		event.Title = "scheduled job declaration is unusable: the last valid declaration stays in effect"
		event.Attrs = collector.Labels{"collector": "scheduledjobs", "reason": reason}
	} else {
		event.Severity = schema.SeverityInfo
		event.Title = "scheduled job declaration is readable again"
		event.Attrs = collector.Labels{"collector": "scheduledjobs"}
	}
	sink.Event(event)
}

type fileFormat struct {
	ScheduledJobs []struct {
		Job   string `yaml:"job"`
		Every string `yaml:"every"`
		Grace string `yaml:"grace"`
	} `yaml:"scheduled_jobs"`
}

// Load reads and validates the declaration file. It returns an error
// wrapping fs.ErrNotExist when the file is absent, and any other error when
// it cannot be read or is invalid. A file with one invalid entry is rejected
// entirely (ADR-0030): a declaration is never silently degraded to "no
// schedule". Error text carries no filesystem path.
func Load(path string) ([]schedule.Declaration, error) {
	f, err := os.Open(path)
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			return nil, pe.Err
		}
		return nil, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		var pe *fs.PathError
		if errors.As(err, &pe) {
			err = pe.Err
		}
		return nil, fmt.Errorf("unreadable: %w", err)
	}
	if len(raw) > maxFileBytes {
		return nil, fmt.Errorf("file larger than %d bytes", maxFileBytes)
	}
	return Parse(raw)
}

// Parse validates declaration content.
func Parse(raw []byte) ([]schedule.Declaration, error) {
	var file fileFormat
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&file); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("invalid YAML: %w", err)
	}
	if len(file.ScheduledJobs) > maxJobs {
		return nil, fmt.Errorf("more than %d scheduled jobs", maxJobs)
	}
	out := make([]schedule.Declaration, 0, len(file.ScheduledJobs))
	seen := make(map[string]bool, len(file.ScheduledJobs))
	for i, entry := range file.ScheduledJobs {
		n := i + 1
		if entry.Job == "" {
			return nil, fmt.Errorf("entry %d: job is required", n)
		}
		if len(entry.Job) > maxNameLen {
			return nil, fmt.Errorf("entry %d: job name longer than %d bytes", n, maxNameLen)
		}
		if seen[entry.Job] {
			return nil, fmt.Errorf("entry %d: duplicate job %q", n, entry.Job)
		}
		seen[entry.Job] = true
		every, err := positiveDuration(entry.Every)
		if err != nil {
			return nil, fmt.Errorf("job %q: every: %w", entry.Job, err)
		}
		grace, err := positiveDuration(entry.Grace)
		if err != nil {
			return nil, fmt.Errorf("job %q: grace: %w", entry.Job, err)
		}
		out = append(out, schedule.Declaration{Job: entry.Job, Every: every, Grace: grace})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Job < out[j].Job })
	return out, nil
}

func positiveDuration(s string) (time.Duration, error) {
	if s == "" {
		return 0, errors.New("is required")
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("not a duration like 24h or 90m")
	}
	if d < time.Second {
		return 0, errors.New("must be at least one second")
	}
	return d, nil
}
