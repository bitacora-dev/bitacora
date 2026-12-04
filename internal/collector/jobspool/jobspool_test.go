package jobspool

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/jobwriter"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

type recordingSink struct {
	jobs []schema.Job
	err  error
	// onAppend runs inside AppendJob, before it returns.
	onAppend func(schema.Job)
}

func (s *recordingSink) Gauge(string, float64, collector.Labels)   {}
func (s *recordingSink) Counter(string, float64, collector.Labels) {}
func (s *recordingSink) Event(collector.Event)                     {}
func (s *recordingSink) Inventory(collector.Inventory)             {}
func (s *recordingSink) LogLines(string, []collector.LogLine)      {}
func (s *recordingSink) AppendJob(job schema.Job) error {
	if s.onAppend != nil {
		s.onAppend(job)
	}
	if s.err != nil {
		return s.err
	}
	s.jobs = append(s.jobs, job)
	return nil
}

func newJob(id, host string) schema.Job {
	start := time.Now().UTC().Add(-time.Minute)
	return schema.Job{
		ID: id, JobName: "backup", HostID: host, StartedAt: start, FinishedAt: start.Add(time.Second),
		Status: schema.JobSuccess, Schema: schema.CurrentSchemaVersion,
	}
}

// spoolJob writes a job exactly the way bitacora-run does.
func spoolJob(t *testing.T, dir string, job schema.Job) {
	t.Helper()
	if _, err := jobwriter.New(filepath.Join(dir, "nope.sock"), dir).Write(job); err != nil {
		t.Fatal(err)
	}
}

func newCollector(t *testing.T, dir, host string) (*Collector, *[]string) {
	t.Helper()
	var logs []string
	c := New()
	c.Logf = func(f string, a ...any) { logs = append(logs, strings.TrimSpace(f)) }
	if err := c.Init(context.Background(), collector.Config{ConfigKey: dir}, &collector.HostInfo{ID: host}); err != nil {
		t.Fatal(err)
	}
	return c, &logs
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestCollectImportsAndRemovesSpooledJob(t *testing.T) {
	dir := t.TempDir()
	spoolJob(t, dir, newJob("job-1", "host-a"))
	c, _ := newCollector(t, dir, "host-a")
	sink := &recordingSink{}

	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != 1 || sink.jobs[0].ID != "job-1" || sink.jobs[0].JobName != "backup" || sink.jobs[0].Status != schema.JobSuccess {
		t.Fatalf("jobs = %+v", sink.jobs)
	}
	if got := names(t, dir); len(got) != 0 {
		t.Fatalf("directory not emptied: %v", got)
	}
}

func TestCollectRemovesFileOnlyAfterHandOff(t *testing.T) {
	dir := t.TempDir()
	spoolJob(t, dir, newJob("job-1", "host-a"))
	c, _ := newCollector(t, dir, "host-a")
	path := filepath.Join(dir, "job-1.json")

	sink := &recordingSink{onAppend: func(schema.Job) {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("file already gone while handing off: %v", err)
		}
	}}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file still present after hand-off: %v", err)
	}
}

func TestCollectKeepsFileWhenBufferRejectsJob(t *testing.T) {
	dir := t.TempDir()
	spoolJob(t, dir, newJob("job-1", "host-a"))
	c, _ := newCollector(t, dir, "host-a")

	failing := &recordingSink{err: errors.New("disk full")}
	if err := c.Collect(context.Background(), failing); err == nil {
		t.Fatal("expected the buffer failure to be reported")
	}
	if got := names(t, dir); len(got) != 1 || got[0] != "job-1.json" {
		t.Fatalf("job file must survive a failed hand-off, got %v", got)
	}

	ok := &recordingSink{}
	if err := c.Collect(context.Background(), ok); err != nil {
		t.Fatal(err)
	}
	if len(ok.jobs) != 1 || len(names(t, dir)) != 0 {
		t.Fatalf("retry did not deliver: jobs=%v files=%v", ok.jobs, names(t, dir))
	}
}

func TestCollectDoesNotResendWhenRemovalFails(t *testing.T) {
	dir := t.TempDir()
	spoolJob(t, dir, newJob("job-1", "host-a"))
	c, _ := newCollector(t, dir, "host-a")
	sink := &recordingSink{}
	// Make the file undeletable: a read-only directory (a no-op for root).
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)

	for i := 0; i < 3; i++ {
		if err := c.Collect(context.Background(), sink); err == nil {
			t.Fatal("expected removal error")
		}
	}
	if len(sink.jobs) != 1 {
		t.Fatalf("job handed off %d times, want 1", len(sink.jobs))
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != 1 || len(names(t, dir)) != 0 {
		t.Fatalf("jobs=%d files=%v", len(sink.jobs), names(t, dir))
	}
}

func TestCollectQuarantinesMalformedEntriesAndDeliversTheRest(t *testing.T) {
	dir := t.TempDir()
	spoolJob(t, dir, newJob("good-1", "host-a"))
	spoolJob(t, dir, newJob("good-2", "host-a"))
	bad := newJob("bad-missing-name", "host-a")
	bad.JobName = ""
	spoolJob(t, dir, bad)
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	write("garbage.json", "{not json")
	write("nodata.json", `{"collector":"x","schema":1}`)
	write("badjob.json", `{"collector":"x","schema":1,"data":"a string"}`)
	write("huge.json", strings.Repeat("x", MaxEntryBytes+10))

	c, logs := newCollector(t, dir, "host-a")
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("malformed entries must not fail the cycle: %v", err)
	}
	if len(sink.jobs) != 2 {
		t.Fatalf("delivered %d jobs, want 2: %+v", len(sink.jobs), sink.jobs)
	}
	if got := names(t, dir); len(got) != 1 || got[0] != RejectedDirName {
		t.Fatalf("top level = %v, want only %s", got, RejectedDirName)
	}
	if got := len(names(t, filepath.Join(dir, RejectedDirName))); got != 5 {
		t.Fatalf("quarantined %d, want 5", got)
	}
	if len(*logs) != 5 {
		t.Fatalf("logged %d rejections, want 5: %v", len(*logs), *logs)
	}

	// Nothing is retried: a second cycle neither re-delivers nor re-logs.
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != 2 || len(*logs) != 5 {
		t.Fatalf("second cycle repeated work: jobs=%d logs=%d", len(sink.jobs), len(*logs))
	}
}

func TestQuarantineIsBounded(t *testing.T) {
	dir := t.TempDir()
	c, _ := newCollector(t, dir, "host-a")
	for i := 0; i < MaxRejected+30; i++ {
		name := "bad-" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".json"
		if err := os.WriteFile(filepath.Join(dir, name), []byte("{"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.Collect(context.Background(), &recordingSink{}); err != nil {
		t.Fatal(err)
	}
	if got := len(names(t, filepath.Join(dir, RejectedDirName))); got > MaxRejected {
		t.Fatalf("rejected holds %d entries, cap is %d", got, MaxRejected)
	}
}

func TestCollectIgnoresTempFilesDirectoriesAndOtherFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub.json"), 0o750); err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{".job-123.tmp", "note.txt", ".hidden.json"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("{"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(dir, "link.json")); err != nil {
		t.Fatal(err)
	}
	c, logs := newCollector(t, dir, "host-a")
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != 0 || len(*logs) != 0 || len(names(t, dir)) != 5 {
		t.Fatalf("ignored files were touched: jobs=%d logs=%v files=%v", len(sink.jobs), *logs, names(t, dir))
	}
}

func TestCollectMissingOrEmptyDirectoryIsNotAnError(t *testing.T) {
	missing, _ := newCollector(t, filepath.Join(t.TempDir(), "absent"), "host-a")
	if err := missing.Collect(context.Background(), &recordingSink{}); err != nil {
		t.Fatalf("missing dir: %v", err)
	}
	empty, _ := newCollector(t, t.TempDir(), "host-a")
	if err := empty.Collect(context.Background(), &recordingSink{}); err != nil {
		t.Fatalf("empty dir: %v", err)
	}
}

func TestCollectHostID(t *testing.T) {
	tests := []struct {
		name, entryHost, want string
		wantLog               bool
	}{
		{"empty is filled with the agent host", "", "host-a", false},
		{"matching is kept", "host-a", "host-a", false},
		{"different is replaced and logged", "other-host", "host-a", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			spoolJob(t, dir, newJob("job-1", tt.entryHost))
			c, logs := newCollector(t, dir, "host-a")
			sink := &recordingSink{}
			if err := c.Collect(context.Background(), sink); err != nil {
				t.Fatal(err)
			}
			if len(sink.jobs) != 1 || sink.jobs[0].HostID != tt.want {
				t.Fatalf("jobs = %+v", sink.jobs)
			}
			if (len(*logs) > 0) != tt.wantLog {
				t.Fatalf("logs = %v, wantLog %v", *logs, tt.wantLog)
			}
		})
	}
}

func TestCollectFallsBackToJobOnSinksWithoutAppendJob(t *testing.T) {
	dir := t.TempDir()
	spoolJob(t, dir, newJob("job-1", "host-a"))
	c, _ := newCollector(t, dir, "host-a")
	sink := &plainJobSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != 1 || len(names(t, dir)) != 0 {
		t.Fatalf("jobs=%v files=%v", sink.jobs, names(t, dir))
	}
}

type plainJobSink struct{ jobs []schema.Job }

func (s *plainJobSink) Gauge(string, float64, collector.Labels)   {}
func (s *plainJobSink) Counter(string, float64, collector.Labels) {}
func (s *plainJobSink) Event(collector.Event)                     {}
func (s *plainJobSink) Inventory(collector.Inventory)             {}
func (s *plainJobSink) LogLines(string, []collector.LogLine)      {}
func (s *plainJobSink) Job(job schema.Job)                        { s.jobs = append(s.jobs, job) }

func TestCollectBoundsWorkPerCycle(t *testing.T) {
	dir := t.TempDir()
	for i := 0; i < MaxPerCycle+5; i++ {
		spoolJob(t, dir, newJob("job-"+string(rune('a'+i%26))+string(rune('a'+i/26)), "host-a"))
	}
	c, _ := newCollector(t, dir, "host-a")
	sink := &recordingSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != MaxPerCycle {
		t.Fatalf("handed off %d, want %d", len(sink.jobs), MaxPerCycle)
	}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != MaxPerCycle+5 {
		t.Fatalf("second cycle total %d", len(sink.jobs))
	}
}

func TestCollectStopsOnCancelledContext(t *testing.T) {
	dir := t.TempDir()
	spoolJob(t, dir, newJob("job-1", "host-a"))
	c, _ := newCollector(t, dir, "host-a")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	sink := &recordingSink{}
	if err := c.Collect(ctx, sink); err == nil || len(sink.jobs) != 0 {
		t.Fatalf("err=%v jobs=%d", err, len(sink.jobs))
	}
}
