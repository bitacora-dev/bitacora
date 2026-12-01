package scheduledjobs

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schedule"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

type recordingSink struct {
	inventories []schema.Inventory
	events      []schema.Event
}

func (s *recordingSink) Gauge(string, float64, collector.Labels)   {}
func (s *recordingSink) Counter(string, float64, collector.Labels) {}
func (s *recordingSink) Event(e collector.Event)                   { s.events = append(s.events, e) }
func (s *recordingSink) LogLines(string, []collector.LogLine)      {}
func (s *recordingSink) Inventory(i collector.Inventory)           { s.inventories = append(s.inventories, i) }

func TestParse(t *testing.T) {
	good := "scheduled_jobs:\n  - job: rclone-sync\n    every: 24h\n    grace: 6h\n  - job: audit\n    every: 90m\n    grace: 10m\n"
	got, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	want := []schedule.Declaration{
		{Job: "audit", Every: 90 * time.Minute, Grace: 10 * time.Minute},
		{Job: "rclone-sync", Every: 24 * time.Hour, Grace: 6 * time.Hour},
	}
	if len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v", got)
	}

	invalid := map[string]string{
		"missing job":        "scheduled_jobs:\n  - every: 24h\n    grace: 1h\n",
		"missing every":      "scheduled_jobs:\n  - job: a\n    grace: 1h\n",
		"missing grace":      "scheduled_jobs:\n  - job: a\n    every: 24h\n",
		"zero every":         "scheduled_jobs:\n  - job: a\n    every: 0s\n    grace: 1h\n",
		"negative grace":     "scheduled_jobs:\n  - job: a\n    every: 24h\n    grace: -1h\n",
		"not a duration":     "scheduled_jobs:\n  - job: a\n    every: 24\n    grace: 1h\n",
		"duplicate job":      "scheduled_jobs:\n  - {job: a, every: 24h, grace: 1h}\n  - {job: a, every: 12h, grace: 1h}\n",
		"unknown field":      "scheduled_jobs:\n  - {job: a, every: 24h, grace: 1h, evry: 1h}\n",
		"malformed yaml":     "scheduled_jobs: [",
		"one bad of several": "scheduled_jobs:\n  - {job: a, every: 24h, grace: 1h}\n  - {job: b, every: 24h}\n",
	}
	for name, content := range invalid {
		if got, err := Parse([]byte(content)); err == nil {
			t.Errorf("%s: accepted %+v", name, got)
		}
	}

	if got, err := Parse([]byte("scheduled_jobs: []\n")); err != nil || len(got) != 0 {
		t.Errorf("an explicitly empty list is valid: %+v %v", got, err)
	}
}

func collect(t *testing.T, c *Collector, sink *recordingSink) {
	t.Helper()
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("Collect must never fail on a bad declaration: %v", err)
	}
}

func newCollector(t *testing.T, path string) *Collector {
	t.Helper()
	c := New()
	if err := c.Init(context.Background(), collector.Config{ConfigKey: path}, &collector.HostInfo{ID: "h"}); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCollectAbsentPublishesNothing(t *testing.T) {
	sink := &recordingSink{}
	c := newCollector(t, filepath.Join(t.TempDir(), "missing.yaml"))
	collect(t, c, sink)
	collect(t, c, sink)
	if len(sink.inventories) != 0 || len(sink.events) != 0 {
		t.Fatalf("absent file must be silent: %+v", sink)
	}
}

func TestCollectValidPublishesOneItemPerJob(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.yaml")
	if err := os.WriteFile(path, []byte("scheduled_jobs:\n  - {job: a, every: 24h, grace: 6h}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	collect(t, newCollector(t, path), sink)
	if len(sink.inventories) != 1 {
		t.Fatalf("inventories = %d", len(sink.inventories))
	}
	inv := sink.inventories[0]
	if inv.Kind != schema.InventoryScheduledJob || inv.HostID != "h" || len(inv.Items) != 1 {
		t.Fatalf("unexpected inventory %+v", inv)
	}
	if err := inv.Validate(); err != nil {
		t.Fatal(err)
	}
	item := inv.Items[0]
	if item.ID != "a" || item.Attrs["every_seconds"] != "86400" || item.Attrs["grace_seconds"] != "21600" {
		t.Fatalf("unexpected item %+v", item)
	}
}

func TestCollectInvalidPublishesNothingAndReportsTransitionsOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.yaml")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	sink := &recordingSink{}
	c := newCollector(t, path)

	write("scheduled_jobs:\n  - {job: a, every: 24h}\n")
	collect(t, c, sink)
	collect(t, c, sink)
	if len(sink.inventories) != 0 {
		t.Fatal("invalid declaration must publish nothing")
	}
	if len(sink.events) != 1 || sink.events[0].Severity != schema.SeverityWarn {
		t.Fatalf("expected one warning, got %+v", sink.events)
	}
	if err := sink.events[0].Validate(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sink.events[0].Attrs["reason"], path) {
		t.Fatal("diagnostic leaks the file path")
	}

	write("scheduled_jobs:\n  - {job: a, every: 24h, grace: 1h}\n")
	collect(t, c, sink)
	if len(sink.inventories) != 1 || len(sink.events) != 2 || sink.events[1].Severity != schema.SeverityInfo {
		t.Fatalf("expected recovery event and inventory: %+v", sink)
	}
}

func TestCollectUnreadablePublishesNothing(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits are not enforced here")
	}
	path := filepath.Join(t.TempDir(), "jobs.yaml")
	if err := os.WriteFile(path, []byte("scheduled_jobs: []\n"), 0o000); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	collect(t, newCollector(t, path), sink)
	if len(sink.inventories) != 0 || len(sink.events) != 1 {
		t.Fatalf("unreadable file: %+v", sink)
	}
	if _, err := Load(path); err == nil || err == fs.ErrNotExist {
		t.Fatalf("Load error = %v", err)
	}
}

func TestLoadRejectsOversizedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.yaml")
	if err := os.WriteFile(path, []byte(strings.Repeat("#", maxFileBytes+10)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Fatal("oversized file accepted")
	}
}
