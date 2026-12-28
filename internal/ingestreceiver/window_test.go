package ingestreceiver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

func TestReceiveBatch_OutOfWindowEventsAreClampedNotDropped(t *testing.T) {
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name    string
		ts      time.Time
		clamped bool
	}{
		{"now", now, false},
		{"backfill after a long outage", now.Add(-6 * 24 * time.Hour), false},
		{"small skew ahead", now.Add(30 * time.Minute), false},
		{"RTC-less board booted in 1970", time.Unix(0, 0).UTC(), true},
		{"clock two hours ahead", now.Add(2 * time.Hour), true},
		{"years ahead", now.AddDate(3, 0, 0), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			events := &captureEvents{}
			r := New(newMetricStore(t), events, &captureLogs{})
			r.now = func() time.Time { return now }
			batch := &bitacorapb.Batch{BatchId: "b", HostId: "host-a",
				Events: []*bitacorapb.Event{validEvent("e1", "host-a", tc.ts)}}
			if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
				t.Fatal(err)
			}
			var got *schema.Event
			diagnostics := 0
			for i := range events.got {
				switch events.got[i].ID {
				case "e1":
					got = &events.got[i]
				default:
					if events.got[i].Type == "ingest.clock_out_of_range" {
						diagnostics++
					}
				}
			}
			if got == nil {
				t.Fatalf("event was dropped: %+v", events.got)
			}
			if !tc.clamped {
				if !got.TS.Equal(tc.ts) || got.Attrs["ts_original"] != "" || diagnostics != 0 {
					t.Fatalf("in-window event must be untouched: %+v (diagnostics %d)", got, diagnostics)
				}
				return
			}
			if !got.TS.Equal(now) {
				t.Fatalf("event stored at %s, want hub receive time %s", got.TS, now)
			}
			orig, err := time.Parse(time.RFC3339Nano, got.Attrs["ts_original"])
			if err != nil || !orig.Equal(tc.ts) {
				t.Fatalf("original timestamp not preserved: %q", got.Attrs["ts_original"])
			}
			if diagnostics != 1 {
				t.Fatalf("want one clock-out-of-range diagnostic, got %d", diagnostics)
			}
		})
	}
}

func TestReceiveBatch_ClampedEventCreatesNoFileForTheOriginalMonthAndSameMonthRetryDoesNotDuplicate(t *testing.T) {
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	events, err := storage.NewSQLiteStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	r := New(newMetricStore(t), events, &captureLogs{})
	r.now = func() time.Time { return now }
	batch := &bitacorapb.Batch{BatchId: "b", HostId: "host-a",
		Events: []*bitacorapb.Event{validEvent("e1", "host-a", time.Unix(0, 0).UTC())}}
	for i := 0; i < 2; i++ { // the second delivery is an agent retry
		if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(dir, "events-*.db"))
	for _, f := range files {
		if strings.Contains(f, "1970") {
			t.Fatalf("a database for the original month was created: %s", f)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "events-2026-09.db")); err != nil {
		t.Fatalf("expected the hub-time month database: %v", err)
	}
	got, err := events.ListEvents(context.Background(), now.Add(-time.Hour), now.Add(time.Hour), "host-a")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range got {
		if e.ID == "e1" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("retried batch duplicated the event: %d copies", n)
	}
}

type countingProcessor struct{ n int }

func (p *countingProcessor) Process(context.Context, schema.LogLine) error { p.n++; return nil }

func TestReceiveBatch_OutOfWindowLogLineIsStoredAndProcessed(t *testing.T) {
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	logs := &captureLogs{}
	proc := &countingProcessor{}
	r := New(newMetricStore(t), &captureEvents{}, logs, WithLogProcessor(proc))
	r.now = func() time.Time { return now }
	batch := &bitacorapb.Batch{BatchId: "b", HostId: "host-a", LogLines: []*bitacorapb.LogLine{
		validLogLine("host-a", now), validLogLine("host-a", now.AddDate(-3, 0, 0))}}
	if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
		t.Fatal(err)
	}
	if len(logs.got) != 2 || proc.n != 2 {
		t.Fatalf("stored=%d processed=%d, want 2 and 2 (extraction clamps its own events)", len(logs.got), proc.n)
	}
}

func countByID(t *testing.T, s storage.Relational, id string, from, to time.Time) int {
	t.Helper()
	got, err := s.ListEvents(context.Background(), from, to, "host-a")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range got {
		if e.ID == id {
			n++
		}
	}
	return n
}

// SQLite dedups by id inside one monthly file only. A clamped event retried
// across a month boundary must still be stored once.
func TestReceiveBatch_ClampedEventRetriedAcrossMonthBoundaryIsStoredOnce(t *testing.T) {
	events, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	r := New(newMetricStore(t), events, &captureLogs{})
	now := time.Date(2026, 9, 30, 23, 59, 59, 0, time.UTC)
	r.now = func() time.Time { return now }
	batch := &bitacorapb.Batch{BatchId: "b", HostId: "host-a",
		Events: []*bitacorapb.Event{validEvent("e1", "host-a", time.Unix(0, 0).UTC())}}
	if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second) // 2026-10-01 00:00:01
	if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
		t.Fatal(err)
	}
	if n := countByID(t, events, "e1", time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 10, 31, 0, 0, 0, 0, time.UTC)); n != 1 {
		t.Fatalf("event stored %d times across the month boundary", n)
	}
}

// An in-window event first stored under its original month, retried after it
// aged past the window (so now clamped), must not be stored a second time.
func TestReceiveBatch_EventRetriedAfterAgingPastTheWindowIsStoredOnce(t *testing.T) {
	events, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer events.Close()
	r := New(newMetricStore(t), events, &captureLogs{})
	orig := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	now := orig.Add(time.Hour)
	r.now = func() time.Time { return now }
	batch := &bitacorapb.Batch{BatchId: "b", HostId: "host-a",
		Events: []*bitacorapb.Event{validEvent("e1", "host-a", orig)}}
	if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
		t.Fatal(err)
	}
	now = orig.Add(10 * 24 * time.Hour) // 2026-09-09: the original is now out of window
	if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
		t.Fatal(err)
	}
	if n := countByID(t, events, "e1", time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)); n != 1 {
		t.Fatalf("event stored %d times", n)
	}
}

func TestReceiveBatch_ClientSuppliedTsOriginalIsReserved(t *testing.T) {
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	events := &captureEvents{}
	r := New(newMetricStore(t), events, &captureLogs{})
	r.now = func() time.Time { return now }
	forged := validEvent("e1", "host-a", now)
	forged.Attrs = map[string]string{schema.AttrOriginalTS: "1999-01-01T00:00:00Z", "keep": "me"}
	old := validEvent("e2", "host-a", time.Unix(0, 0).UTC())
	old.Attrs = map[string]string{schema.AttrOriginalTS: "forged"}
	if err := r.ReceiveBatch(context.Background(), "host-a", &bitacorapb.Batch{BatchId: "b", HostId: "host-a", Events: []*bitacorapb.Event{forged, old}}); err != nil {
		t.Fatal(err)
	}
	for _, e := range events.got {
		switch e.ID {
		case "e1":
			if _, present := e.Attrs[schema.AttrOriginalTS]; present || e.Attrs["keep"] != "me" {
				t.Fatalf("in-window event: reserved attr must be dropped, others kept: %v", e.Attrs)
			}
		case "e2":
			if e.Attrs[schema.AttrOriginalTS] != time.Unix(0, 0).UTC().Format(time.RFC3339Nano) {
				t.Fatalf("a clamped event must carry the real original, not the forged one: %v", e.Attrs)
			}
		}
	}
}

func TestReceiveBatch_OutOfWindowLogLineEmitsTheClockDiagnosticOnce(t *testing.T) {
	now := time.Date(2026, 9, 18, 12, 0, 0, 0, time.UTC)
	events := &captureEvents{}
	r := New(newMetricStore(t), events, &captureLogs{}, WithLogProcessor(&countingProcessor{}))
	r.now = func() time.Time { return now }
	batch := &bitacorapb.Batch{BatchId: "b", HostId: "host-a", LogLines: []*bitacorapb.LogLine{
		validLogLine("host-a", time.Unix(0, 0).UTC()), validLogLine("host-a", time.Unix(0, 0).UTC()), validLogLine("host-a", time.Unix(5, 0).UTC())}}
	if err := r.ReceiveBatch(context.Background(), "host-a", batch); err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range events.got {
		if e.Type == "ingest.clock_out_of_range" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("want one rate-limited clock diagnostic for out-of-window log lines, got %d (events %d: the diagnostic must not feed back)", n, len(events.got))
	}
}
