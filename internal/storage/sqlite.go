package storage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// SQLiteStore is the default Relational backend (ADR-0003): WAL mode, one
// database file per month, a single writer goroutine so every write is
// serialized and readers never contend with each other over SQLite's write
// lock.
type SQLiteStore struct {
	dir string

	writeCh chan writeRequest
	closeCh chan struct{}
	wg      sync.WaitGroup

	mu  sync.Mutex
	dbs map[string]*sql.DB

	invMu sync.Mutex
	invDB *sql.DB

	hostMu  sync.Mutex
	hostsDB *sql.DB
	jobMu   sync.Mutex
	jobsDB  *sql.DB
}

var _ Relational = (*SQLiteStore)(nil)

type writeRequest struct {
	fn   func(ctx context.Context) error
	done chan error
}

// NewSQLiteStore opens (lazily, per month, on first use) SQLite databases
// under dir and starts the single writer goroutine.
func NewSQLiteStore(dir string) (*SQLiteStore, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, fmt.Errorf("creating storage dir %s: %w", dir, err)
	}

	s := &SQLiteStore{
		dir:     dir,
		writeCh: make(chan writeRequest),
		closeCh: make(chan struct{}),
		dbs:     make(map[string]*sql.DB),
	}
	s.wg.Add(1)
	go s.writerLoop()
	return s, nil
}

func (s *SQLiteStore) writerLoop() {
	defer s.wg.Done()
	for {
		select {
		case req := <-s.writeCh:
			req.done <- req.fn(context.Background())
		case <-s.closeCh:
			return
		}
	}
}

// enqueueWrite is the only path any write takes — ADR-0003: "Todas las
// escrituras a SQLite pasan por una única goroutine con cola."
func (s *SQLiteStore) enqueueWrite(ctx context.Context, fn func(ctx context.Context) error) error {
	done := make(chan error, 1)
	select {
	case s.writeCh <- writeRequest{fn: fn, done: done}:
	case <-ctx.Done():
		return ctx.Err()
	case <-s.closeCh:
		return fmt.Errorf("storage is closed")
	}
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops the writer goroutine and closes every open month database.
func (s *SQLiteStore) Close() error {
	close(s.closeCh)
	s.wg.Wait()

	s.mu.Lock()
	var firstErr error
	for _, db := range s.dbs {
		if err := db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.mu.Unlock()

	s.invMu.Lock()
	defer s.invMu.Unlock()
	if s.invDB != nil {
		if err := s.invDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if s.hostsDB != nil {
		if err := s.hostsDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	s.jobMu.Lock()
	defer s.jobMu.Unlock()
	if s.jobsDB != nil {
		if err := s.jobsDB.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func monthKey(t time.Time) string {
	return t.UTC().Format("2006-01")
}

func (s *SQLiteStore) pathForMonth(month string) string {
	return filepath.Join(s.dir, fmt.Sprintf("events-%s.db", month))
}

// monthExists reports whether a month already has a database, open or on
// disk, without creating anything.
func (s *SQLiteStore) monthExists(month string) bool {
	s.mu.Lock()
	_, open := s.dbs[month]
	s.mu.Unlock()
	if open {
		return true
	}
	_, err := os.Stat(s.pathForMonth(month))
	return err == nil
}

// monthDB returns the (lazily opened, migrated, cached) *sql.DB for a
// month. Safe to call from any goroutine — opening/caching is guarded by a
// mutex independently of the write serialization above, since SQLite in
// WAL mode allows concurrent readers alongside the single writer.
func (s *SQLiteStore) monthDB(month string) (*sql.DB, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if db, ok := s.dbs[month]; ok {
		return db, nil
	}

	db, err := sql.Open("sqlite", s.pathForMonth(month))
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", month, err)
	}

	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA busy_timeout=5000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("applying %q to %s: %w", pragma, month, err)
		}
	}

	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrating %s: %w", month, err)
	}

	s.dbs[month] = db
	return db, nil
}

// InsertEvent implements Relational.
func (s *SQLiteStore) InsertEvent(ctx context.Context, e schema.Event) error {
	if err := e.Validate(); err != nil {
		return fmt.Errorf("invalid event: %w", err)
	}

	month := monthKey(e.TS)
	earlier := s.earlierCopyMonths(e, month)
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		// A clamped event (stored at hub time, original in attrs) can be
		// retried after the month rolled over, or after its original time
		// aged out of the window, so an earlier copy may sit in another
		// monthly file, where ON CONFLICT(id) cannot see it. Look only in
		// the few files an earlier copy can be in, and only ones that exist.
		for _, m := range earlier {
			db, err := s.monthDB(m)
			if err != nil {
				return err
			}
			var one int
			switch err := db.QueryRowContext(ctx, `SELECT 1 FROM events WHERE id = ? LIMIT 1`, e.ID).Scan(&one); {
			case err == nil:
				return nil // already stored
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
		}
		db, err := s.monthDB(month)
		if err != nil {
			return err
		}
		return insertEvent(ctx, db, e)
	})
}

// earlierCopyMonths lists the existing monthly files, other than month, that
// may already hold an earlier copy of a clamped event: the month before the
// hub-time month (a retry after the month rolled over) and the month of the
// original timestamp (first stored in-window under its own month). Files are
// never created for the lookup. Normal events return nil.
func (s *SQLiteStore) earlierCopyMonths(e schema.Event, month string) []string {
	raw, ok := e.Attrs[schema.AttrOriginalTS]
	if !ok {
		return nil
	}
	candidates := []string{monthKey(time.Date(e.TS.UTC().Year(), e.TS.UTC().Month()-1, 1, 0, 0, 0, 0, time.UTC))}
	if orig, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		candidates = append(candidates, monthKey(orig))
	}
	var out []string
	seen := map[string]bool{month: true}
	for _, m := range candidates {
		if !seen[m] && s.monthExists(m) {
			seen[m] = true
			out = append(out, m)
		}
	}
	return out
}

func insertEvent(ctx context.Context, db *sql.DB, e schema.Event) error {
	subjectJSON, err := json.Marshal(e.Subject)
	if err != nil {
		return fmt.Errorf("marshaling subject: %w", err)
	}
	attrsJSON, err := json.Marshal(e.Attrs)
	if err != nil {
		return fmt.Errorf("marshaling attrs: %w", err)
	}
	logRefsJSON, err := json.Marshal(e.LogRefs)
	if err != nil {
		return fmt.Errorf("marshaling log_refs: %w", err)
	}

	var tsReceived any
	if !e.TSReceived.IsZero() {
		tsReceived = e.TSReceived.UnixMilli()
	}

	res, err := db.ExecContext(ctx, `
		INSERT INTO events (id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(id) DO NOTHING
	`, e.ID, e.TS.UnixMilli(), tsReceived, e.HostID, e.Source, e.Type, string(e.Severity), e.Title,
		string(subjectJSON), string(attrsJSON), e.Fingerprint, string(logRefsJSON), e.Schema)
	if err != nil {
		return fmt.Errorf("inserting event %s: %w", e.ID, err)
	}

	inserted, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("checking insert result for event %s: %w", e.ID, err)
	}
	if inserted == 0 {
		// Already present — inserting into events_fts again would create a
		// duplicate row, since FTS5 has no unique constraint on id.
		return nil
	}

	if _, err := db.ExecContext(ctx, `INSERT INTO events_fts (id, title) VALUES (?, ?)`, e.ID, e.Title); err != nil {
		return fmt.Errorf("indexing event %s title: %w", e.ID, err)
	}
	return nil
}

// inventoryDB returns the (lazily opened, migrated, cached) *sql.DB for
// inventories — a single unsharded file, unlike the per-month event
// databases, since Inventory has no time dimension to shard by.
func (s *SQLiteStore) inventoryDB() (*sql.DB, error) {
	s.invMu.Lock()
	defer s.invMu.Unlock()

	if s.invDB != nil {
		return s.invDB, nil
	}

	db, err := sql.Open("sqlite", filepath.Join(s.dir, "inventory.db"))
	if err != nil {
		return nil, fmt.Errorf("opening inventory db: %w", err)
	}

	for _, pragma := range []string{
		"PRAGMA journal_mode=WAL",
		"PRAGMA synchronous=NORMAL",
		"PRAGMA busy_timeout=5000",
	} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("applying %q to inventory db: %w", pragma, err)
		}
	}

	for _, stmt := range inventoryMigrations {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrating inventory db: %w", err)
		}
	}
	if err := ensureSQLiteColumns(db, inventoryColumns); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrating inventory db: %w", err)
	}

	s.invDB = db
	return db, nil
}

// UpsertInventory implements Relational.
func (s *SQLiteStore) UpsertInventory(ctx context.Context, inv schema.Inventory) error {
	_, err := s.UpsertInventoryWithResult(ctx, inv)
	return err
}

// UpsertInventoryWithResult reports a significant discarded older measurement.
func (s *SQLiteStore) UpsertInventoryWithResult(ctx context.Context, inv schema.Inventory) (bool, error) {
	if err := inv.Validate(); err != nil {
		return false, fmt.Errorf("invalid inventory: %w", err)
	}

	row, err := newInventoryRow(inv)
	if err != nil {
		return false, err
	}

	var ignored atomic.Bool
	err = s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.inventoryDB()
		if err != nil {
			return err
		}
		result, err := db.ExecContext(ctx, `
			INSERT INTO inventories (host_id, kind, reported_at, schema, items_json, attrs_json, window_end)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(host_id, kind) DO UPDATE SET
				reported_at = excluded.reported_at,
				schema = excluded.schema,
				items_json = excluded.items_json,
				attrs_json = excluded.attrs_json,
				window_end = excluded.window_end
			`+inventoryUpsertGuard(`?`),
			inv.HostID, string(inv.Kind), inv.ReportedAt.UnixMilli(), inv.Schema, row.items, row.attrs, row.windowEnd, inventoryGuardHorizon(time.Now()))
		if err != nil {
			return fmt.Errorf("upserting inventory %s/%s: %w", inv.HostID, inv.Kind, err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 && row.windowEnd.Valid {
			var stored int64
			if err := db.QueryRowContext(ctx, `SELECT window_end FROM inventories WHERE host_id = ? AND kind = ?`, inv.HostID, string(inv.Kind)).Scan(&stored); err != nil {
				return err
			}
			ignored.Store(stored-row.windowEnd.Int64 > measurementReorderMargin.Milliseconds())
		}
		return nil
	})
	return ignored.Load(), err
}

// GetInventory implements Relational.
func (s *SQLiteStore) GetInventory(ctx context.Context, hostID string, kind schema.InventoryKind) (schema.Inventory, bool, error) {
	db, err := s.inventoryDB()
	if err != nil {
		return schema.Inventory{}, false, err
	}
	row := db.QueryRowContext(ctx, inventorySelect+` WHERE host_id = ? AND kind = ?`, hostID, string(kind))
	return scanInventory(row)
}

func (s *SQLiteStore) hostDatabase() (*sql.DB, error) {
	s.hostMu.Lock()
	defer s.hostMu.Unlock()
	if s.hostsDB != nil {
		return s.hostsDB, nil
	}
	db, err := sql.Open("sqlite", filepath.Join(s.dir, "hosts.db"))
	if err != nil {
		return nil, fmt.Errorf("opening hosts db: %w", err)
	}
	for _, pragma := range []string{"PRAGMA journal_mode=WAL", "PRAGMA synchronous=NORMAL", "PRAGMA busy_timeout=5000"} {
		if _, err := db.Exec(pragma); err != nil {
			db.Close()
			return nil, fmt.Errorf("applying %q to hosts db: %w", pragma, err)
		}
	}
	for _, stmt := range hostMigrations {
		if _, err := db.Exec(stmt); err != nil {
			db.Close()
			return nil, fmt.Errorf("migrating hosts db: %w", err)
		}
	}
	if err := ensureSQLiteColumns(db, hostColumns); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrating hosts db: %w", err)
	}
	s.hostsDB = db
	return db, nil
}

// CreateHost implements Relational.
func (s *SQLiteStore) CreateHost(ctx context.Context, hostID, name string) error {
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.hostDatabase()
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `INSERT INTO hosts (id, name) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET name = excluded.name`, hostID, name)
		if err != nil {
			return fmt.Errorf("creating host %s: %w", hostID, err)
		}
		return nil
	})
}

// HostExists implements Relational.
func (s *SQLiteStore) HostExists(ctx context.Context, hostID string) (bool, error) {
	db, err := s.hostDatabase()
	if err != nil {
		return false, err
	}
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM hosts WHERE id = ?)`, hostID).Scan(&exists); err != nil {
		return false, fmt.Errorf("checking host %s: %w", hostID, err)
	}
	return exists, nil
}

// RecordHostManifest implements Relational.
func (s *SQLiteStore) RecordHostManifest(ctx context.Context, hostID, hostname, agentVersion string, receivedAt time.Time) error {
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.hostDatabase()
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `INSERT INTO hosts (id, hostname, agent_version, last_seen_at) VALUES (?, ?, ?, ?) ON CONFLICT(id) DO UPDATE SET hostname = excluded.hostname, agent_version = excluded.agent_version, last_seen_at = excluded.last_seen_at`, hostID, hostname, agentVersion, receivedAt.UnixMilli())
		if err != nil {
			return fmt.Errorf("recording manifest for host %s: %w", hostID, err)
		}
		return nil
	})
}

// RecordHostCapabilities implements Relational.
func (s *SQLiteStore) RecordHostCapabilities(ctx context.Context, hostID string, capabilities []byte) error {
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.hostDatabase()
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `INSERT INTO hosts (id, capabilities_json) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET capabilities_json = excluded.capabilities_json`, hostID, string(capabilities))
		if err != nil {
			return fmt.Errorf("recording capabilities for host %s: %w", hostID, err)
		}
		return nil
	})
}

// GetHostCapabilities implements Relational.
func (s *SQLiteStore) GetHostCapabilities(ctx context.Context, hostID string) ([]byte, bool, error) {
	db, err := s.hostDatabase()
	if err != nil {
		return nil, false, err
	}
	return scanHostCapabilities(db.QueryRowContext(ctx, `SELECT capabilities_json FROM hosts WHERE id = ?`, hostID), hostID)
}

// RecordHostSeen implements Relational.
func (s *SQLiteStore) RecordHostSeen(ctx context.Context, hostID string, receivedAt time.Time) error {
	return s.enqueueWrite(ctx, func(ctx context.Context) error {
		db, err := s.hostDatabase()
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `INSERT INTO hosts (id, last_seen_at) VALUES (?, ?) ON CONFLICT(id) DO UPDATE SET last_seen_at = excluded.last_seen_at`, hostID, receivedAt.UnixMilli())
		if err != nil {
			return fmt.Errorf("recording seen host %s: %w", hostID, err)
		}
		return nil
	})
}

// ListHosts implements Relational.
func (s *SQLiteStore) ListHosts(ctx context.Context) ([]schema.Host, error) {
	db, err := s.hostDatabase()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT id, name, hostname, agent_version, last_seen_at FROM hosts ORDER BY CASE WHEN name = '' THEN hostname ELSE name END, id`)
	if err != nil {
		return nil, fmt.Errorf("listing hosts: %w", err)
	}
	return scanHosts(rows)
}

func monthsBetween(from, to time.Time) []string {
	if to.Before(from) {
		return nil
	}
	var months []string
	seen := make(map[string]bool)
	// Step from the first day of from's month: AddDate(0, 1, 0) on the 29th to
	// 31st overflows into the month after next and would skip a month.
	start := from.UTC()
	for cur := time.Date(start.Year(), start.Month(), 1, 0, 0, 0, 0, time.UTC); !cur.After(to.UTC()); cur = cur.AddDate(0, 1, 0) {
		key := monthKey(cur)
		if !seen[key] {
			seen[key] = true
			months = append(months, key)
		}
	}
	// AddDate stepping by whole months can undershoot the final month when
	// `to` and `from` land on different days of the month; make sure `to`
	// itself is always included.
	toKey := monthKey(to)
	if !seen[toKey] {
		months = append(months, toKey)
	}
	return months
}

// ListEvents implements Relational using SQLite's ATTACH DATABASE to query
// across every month file the range touches in one statement (ADR-0003).
// ATTACH is per-connection state, so this grabs one dedicated *sql.Conn for
// the whole operation instead of letting database/sql's pool hand out a
// different underlying connection between the ATTACH and the query.
func (s *SQLiteStore) ListEvents(ctx context.Context, from, to time.Time, hostID string) ([]schema.Event, error) {
	months := monthsBetween(from, to)
	if len(months) == 0 {
		return nil, nil
	}

	// Ensure every touched month has a migrated file to attach, including
	// months with no events yet.
	for _, m := range months {
		if _, err := s.monthDB(m); err != nil {
			return nil, fmt.Errorf("preparing month %s: %w", m, err)
		}
	}

	attachDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, fmt.Errorf("opening attach connection: %w", err)
	}
	defer attachDB.Close()
	attachDB.SetMaxOpenConns(1)

	conn, err := attachDB.Conn(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquiring dedicated connection: %w", err)
	}
	defer conn.Close()

	var unionParts []string
	for i, m := range months {
		alias := fmt.Sprintf("m%d", i)
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("ATTACH DATABASE ? AS %s", alias), s.pathForMonth(m)); err != nil {
			return nil, fmt.Errorf("attaching %s: %w", m, err)
		}
		unionParts = append(unionParts, fmt.Sprintf("SELECT id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema FROM %s.events", alias))
	}

	query := fmt.Sprintf(`
		SELECT id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema
		FROM (%s)
		WHERE ts BETWEEN ? AND ? AND (? = '' OR host_id = ?)
		ORDER BY ts ASC
	`, strings.Join(unionParts, " UNION ALL "))

	rows, err := conn.QueryContext(ctx, query, from.UnixMilli(), to.UnixMilli(), hostID, hostID)
	if err != nil {
		return nil, fmt.Errorf("querying events: %w", err)
	}
	defer rows.Close()

	return scanEvents(rows)
}

// monthsWithEvents returns every month that already has an event database,
// newest first. ListEvents derives its month list from the range it was
// given; ListLatestEvents has no range to derive one from, so it has to
// discover what exists on disk.
func (s *SQLiteStore) monthsWithEvents() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, fmt.Errorf("reading storage dir %s: %w", s.dir, err)
	}

	seen := make(map[string]bool)
	var months []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		month, ok := monthFromEventFilename(entry.Name())
		if !ok || seen[month] {
			continue
		}
		seen[month] = true
		months = append(months, month)
	}

	// A month opened in this process is a month with a database, even if
	// the directory listing above raced its creation.
	s.mu.Lock()
	for month := range s.dbs {
		if !seen[month] {
			seen[month] = true
			months = append(months, month)
		}
	}
	s.mu.Unlock()

	// "2006-01" sorts lexicographically the same way it sorts
	// chronologically, so reverse string order is newest first.
	sort.Sort(sort.Reverse(sort.StringSlice(months)))
	return months, nil
}

// monthFromEventFilename recognizes exactly the files pathForMonth creates.
// SQLite's WAL sidecars (`-wal`, `-shm`) share the prefix and must not be
// mistaken for a month of their own.
func monthFromEventFilename(name string) (string, bool) {
	month, ok := strings.CutPrefix(name, "events-")
	if !ok {
		return "", false
	}
	month, ok = strings.CutSuffix(month, ".db")
	if !ok {
		return "", false
	}
	if _, err := time.Parse("2006-01", month); err != nil {
		return "", false
	}
	return month, true
}

// ListLatestEvents implements Relational. An event is stored in the month
// file its own ts falls in, so walking the months newest-first and stopping
// as soon as limit rows are collected reads one file in the ordinary case.
// That also keeps this away from ATTACH: SQLITE_MAX_ATTACHED defaults to 10
// databases, and an unbounded history is not bounded by ten months.
func (s *SQLiteStore) ListLatestEvents(ctx context.Context, hostID string, limit int) ([]schema.Event, error) {
	if limit <= 0 {
		return []schema.Event{}, nil
	}

	months, err := s.monthsWithEvents()
	if err != nil {
		return nil, err
	}

	out := make([]schema.Event, 0, limit)
	for _, month := range months {
		db, err := s.monthDB(month)
		if err != nil {
			return nil, fmt.Errorf("preparing month %s: %w", month, err)
		}
		rows, err := db.QueryContext(ctx, `
			SELECT id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema
			FROM events
			WHERE (? = '' OR host_id = ?)
			ORDER BY ts DESC, id DESC
			LIMIT ?
		`, hostID, hostID, limit-len(out))
		if err != nil {
			return nil, fmt.Errorf("querying latest events in %s: %w", month, err)
		}
		found, err := scanEvents(rows)
		rows.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, found...)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// ListEventPage implements Relational with database-side filtering and
// pagination across the monthly event files.
func (s *SQLiteStore) ListEventPage(ctx context.Context, from, to time.Time, hostID, severity, eventType string, limit, offset int) ([]schema.Event, int, error) {
	limit, offset, err := checkEventPage(from, to, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	// Only months that already hold a database file are read: opening a month
	// creates its file, and a read must never create storage.
	var months []string
	for _, m := range monthsBetween(from, to) {
		if !s.monthExists(m) {
			continue
		}
		if _, err := s.monthDB(m); err != nil {
			return nil, 0, fmt.Errorf("preparing month %s: %w", m, err)
		}
		months = append(months, m)
	}
	if len(months) == 0 {
		return []schema.Event{}, 0, nil
	}

	attachDB, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, 0, fmt.Errorf("opening attach connection: %w", err)
	}
	defer attachDB.Close()
	attachDB.SetMaxOpenConns(1)
	conn, err := attachDB.Conn(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("acquiring dedicated connection: %w", err)
	}
	defer conn.Close()

	var unionParts []string
	for i, m := range months {
		alias := fmt.Sprintf("m%d", i)
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("ATTACH DATABASE ? AS %s", alias), s.pathForMonth(m)); err != nil {
			return nil, 0, fmt.Errorf("attaching %s: %w", m, err)
		}
		unionParts = append(unionParts, fmt.Sprintf("SELECT id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema FROM %s.events", alias))
	}

	base := fmt.Sprintf(` FROM (%s) WHERE ts BETWEEN ? AND ? AND (? = '' OR host_id = ?) AND (? = '' OR severity = ?) AND (? = '' OR type = ?)`, strings.Join(unionParts, " UNION ALL "))
	args := []any{from.UnixMilli(), to.UnixMilli(), hostID, hostID, severity, severity, eventType, eventType}
	var total int
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*)"+base, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("counting events: %w", err)
	}
	rows, err := conn.QueryContext(ctx, `SELECT id, ts, ts_received, host_id, source, type, severity, title, subject_json, attrs_json, fingerprint, log_refs_json, schema`+base+` ORDER BY ts DESC, id DESC LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("querying event page: %w", err)
	}
	defer rows.Close()
	events, err := scanEvents(rows)
	if err != nil {
		return nil, 0, err
	}
	return events, total, nil
}

// SearchEventTitles implements Relational, demonstrating that FTS5 is
// available and wired up (ADR-0003's acceptance requirement), not just
// present as an unused virtual table.
func (s *SQLiteStore) SearchEventTitles(ctx context.Context, query string, limit int) ([]schema.Event, error) {
	s.mu.Lock()
	months := make([]string, 0, len(s.dbs))
	for m := range s.dbs {
		months = append(months, m)
	}
	s.mu.Unlock()

	var all []schema.Event
	for _, month := range months {
		db, err := s.monthDB(month)
		if err != nil {
			return nil, err
		}

		rows, err := db.QueryContext(ctx, `
			SELECT e.id, e.ts, e.ts_received, e.host_id, e.source, e.type, e.severity, e.title, e.subject_json, e.attrs_json, e.fingerprint, e.log_refs_json, e.schema
			FROM events_fts f
			JOIN events e ON e.id = f.id
			WHERE events_fts MATCH ?
			ORDER BY e.ts DESC
			LIMIT ?
		`, query, limit)
		if err != nil {
			return nil, fmt.Errorf("searching %s: %w", month, err)
		}
		found, err := scanEvents(rows)
		rows.Close()
		if err != nil {
			return nil, err
		}
		all = append(all, found...)
	}

	return all, nil
}

func scanEvents(rows *sql.Rows) ([]schema.Event, error) {
	var events []schema.Event
	for rows.Next() {
		var (
			e                                             schema.Event
			tsMillis                                      int64
			tsReceivedMillis                              sql.NullInt64
			severity, subjectJSON, attrsJSON, logRefsJSON sql.NullString
		)
		if err := rows.Scan(&e.ID, &tsMillis, &tsReceivedMillis, &e.HostID, &e.Source, &e.Type, &severity, &e.Title,
			&subjectJSON, &attrsJSON, &logRefsJSON, &e.Fingerprint, &e.Schema); err != nil {
			return nil, fmt.Errorf("scanning event row: %w", err)
		}

		e.TS = time.UnixMilli(tsMillis).UTC()
		if tsReceivedMillis.Valid {
			e.TSReceived = time.UnixMilli(tsReceivedMillis.Int64).UTC()
		}
		e.Severity = schema.Severity(severity.String)

		if subjectJSON.Valid && subjectJSON.String != "" {
			_ = json.Unmarshal([]byte(subjectJSON.String), &e.Subject)
		}
		if attrsJSON.Valid && attrsJSON.String != "" {
			_ = json.Unmarshal([]byte(attrsJSON.String), &e.Attrs)
		}
		if logRefsJSON.Valid && logRefsJSON.String != "" {
			_ = json.Unmarshal([]byte(logRefsJSON.String), &e.LogRefs)
		}

		events = append(events, e)
	}
	return events, rows.Err()
}
