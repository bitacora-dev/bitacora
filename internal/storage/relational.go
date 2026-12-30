// Package storage implements Bitácora's relational storage layer — "Capa 3"
// of ADR-0003: events, jobs, alerts and their history, hosts, capability
// manifests, the log block index, config, users and tokens.
//
// Only the Event-related methods are implemented so far; the rest need
// their own canonical schema types (Job, Alert, Host) before a Relational
// method can be written against them meaningfully — see the followups on
// this task.
package storage

import (
	"context"
	"errors"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// ErrJobTransition is returned when an operation would mutate a terminal
// Job, or otherwise violates the only allowed lifecycle: running -> terminal.
var ErrJobTransition = errors.New("invalid job state transition")

// ErrRangeTooLarge is returned by ListEventPage when the requested time range
// exceeds MaxEventPageRange.
var ErrRangeTooLarge = errors.New("time range too large")

// MaxEventPageRange bounds one event-history page query. It matches the log
// history limit (logstore.MaxQueryRange) so both history endpoints share one
// convention, and it keeps a single read from touching more than a few
// monthly SQLite files.
const MaxEventPageRange = 31 * 24 * time.Hour

// MaxEventPageLimit caps the rows one ListEventPage call returns, whatever
// the caller asks for.
const MaxEventPageLimit = 500

// checkEventPage validates and normalises ListEventPage's bounds so every
// backend enforces them below the HTTP layer.
func checkEventPage(from, to time.Time, limit, offset int) (int, int, error) {
	if to.Sub(from) > MaxEventPageRange {
		return 0, 0, ErrRangeTooLarge
	}
	if limit < 1 || limit > MaxEventPageLimit {
		limit = MaxEventPageLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset, nil
}

// Relational is the storage interface every backend implements. The
// interface must stay backend-agnostic so a PostgreSQL implementation can
// be added later without touching any caller (ADR-0003).
type Relational interface {
	// InsertEvent stores one event. Inserting the same event ID twice is a
	// no-op, not an error — helpers and collectors may retry.
	InsertEvent(ctx context.Context, e schema.Event) error

	// ListEvents returns every event in [from, to] for hostID, or for every
	// host if hostID is empty, ordered by ts ascending.
	ListEvents(ctx context.Context, from, to time.Time, hostID string) ([]schema.Event, error)

	// ListLatestEvents returns at most limit events for hostID, or for every
	// host if hostID is empty, newest first and with no lower time bound.
	//
	// This is deliberately not ListEvents with a very old `from`. The
	// dashboard asks "what happened last on this host", not "what happened
	// in the last N minutes": a host that has been quiet all morning must
	// still get rows instead of an empty panel, and the answer must not
	// grow with how long the hub has been running.
	ListLatestEvents(ctx context.Context, hostID string, limit int) ([]schema.Event, error)

	// InsertJob remains for producers that only report historical terminal jobs.
	InsertJob(ctx context.Context, job schema.Job) error
	CreateJob(ctx context.Context, job schema.Job) error
	FinishJob(ctx context.Context, job schema.Job) error
	GetJob(ctx context.Context, hostID, jobID string) (schema.Job, bool, error)
	AppendJobOutput(ctx context.Context, hostID string, line schema.JobOutputLine) error
	ListJobOutput(ctx context.Context, hostID, jobID string, afterSequence int64, limit int) ([]schema.JobOutputLine, int64, error)
	ListJobs(ctx context.Context, from, to time.Time, hostID string) ([]schema.Job, error)

	// ListLatestJobs returns at most limit jobs for hostID, or for every
	// host if hostID is empty, with no lower time bound. They are ordered
	// by the instant the operation last moved: finished_at once it is
	// terminal, started_at while it is still running. ListJobs answers
	// "which operations finished in this range" and therefore cannot see a
	// backup that is running right now; the recent-operations panel must.
	ListLatestJobs(ctx context.Context, hostID string, limit int) ([]schema.Job, error)

	// LatestJobsByName returns, for each of names that has at least one
	// job on hostID, the job with the greatest started_at whatever its
	// status (ties broken by id). ADR-0030 measures lateness from that run,
	// which can be older than any bounded "recent jobs" page.
	LatestJobsByName(ctx context.Context, hostID string, names []string) ([]schema.Job, error)

	// ListEventPage returns one newest-first, filtered page plus the total
	// number of matching events. The limit and offset are applied by the
	// database so history consumers never materialize an arbitrary range.
	ListEventPage(ctx context.Context, from, to time.Time, hostID, severity, eventType string, limit, offset int) ([]schema.Event, int, error)

	// SearchEventTitles returns events whose title matches an FTS5 query
	// (see https://www.sqlite.org/fts5.html for query syntax), most
	// recent first.
	SearchEventTitles(ctx context.Context, query string, limit int) ([]schema.Event, error)

	// UpsertInventory replaces the stored Inventory for (inv.HostID,
	// inv.Kind) with inv in full (ADR-0015: a declarative snapshot, never
	// appended). Unlike events, an Inventory has no history here — only
	// its latest snapshot. A measurement inventory (ADR-0033) whose
	// window_end is earlier than the stored one's is ignored without
	// error, so a late backfill never replaces a newer snapshot.
	UpsertInventory(ctx context.Context, inv schema.Inventory) error

	// GetInventory returns the latest stored Inventory for hostID/kind, or
	// ok=false if nothing has been reported yet.
	GetInventory(ctx context.Context, hostID string, kind schema.InventoryKind) (inv schema.Inventory, ok bool, err error)

	// CreateHost stores the optional operator-assigned name at enrollment.
	CreateHost(ctx context.Context, hostID, name string) error

	// HostExists reports whether a host record exists, by primary key.
	HostExists(ctx context.Context, hostID string) (bool, error)

	// RecordHostManifest updates the agent-reported identity and the time at
	// which the hub received its authenticated manifest.
	RecordHostManifest(ctx context.Context, hostID, hostname, agentVersion string, receivedAt time.Time) error

	// RecordHostCapabilities stores the capability object of the host's
	// latest manifest (ADR-0004), replacing the previous one in full. The
	// hub keeps it so the panel can tell a capability the agent never
	// declared from one it declared unavailable, with its reason
	// (ADR-0033 section 5). capabilities is the manifest's JSON object.
	RecordHostCapabilities(ctx context.Context, hostID string, capabilities []byte) error

	// GetHostCapabilities returns the stored capability object, or
	// ok=false when the host never sent one.
	GetHostCapabilities(ctx context.Context, hostID string) (capabilities []byte, ok bool, err error)

	// RecordHostSeen records an authenticated ingestion without requiring a
	// manifest. It creates legacy hosts on first ingest and preserves any
	// identity metadata a newer agent has already reported.
	RecordHostSeen(ctx context.Context, hostID string, receivedAt time.Time) error

	// ListHosts returns all known hosts, ordered by their display identity.
	ListHosts(ctx context.Context) ([]schema.Host, error)

	// Close releases every resource the store holds open.
	Close() error
}
