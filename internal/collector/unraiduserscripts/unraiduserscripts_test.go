package unraiduserscripts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

const testHost = "nas-ejemplo"

// cet is the host zone of the fixtures: the plugin writes its markers in the
// host's zone, without a zone suffix.
var cet = time.FixedZone("CET", 3600)

func at(y int, mo time.Month, d, h, mi, s int) time.Time {
	return time.Date(y, mo, d, h, mi, s, 0, cet)
}

// Canaries: strings that only exist in a script body, in argumentDefault or
// in a log's output. None may ever reach the sink.
var canaries = []string{"body-canary", "argument-canary", "rsync", "sending incremental", "PASSWORD", "4242", "startBackground", "tmpScripts", "/boot/config", "/tmp/user.scripts", "schedule0", "log.txt"}

type fakeSink struct {
	inventories []schema.Inventory
	jobs        []schema.Job
	events      []schema.Event
	other       int
	// invalid holds what the hub's ingest validator rejected: every
	// snapshot the collector publishes must pass it (review of PR #206, M1).
	invalid []error
}

func (s *fakeSink) Gauge(string, float64, collector.Labels)   { s.other++ }
func (s *fakeSink) Counter(string, float64, collector.Labels) { s.other++ }
func (s *fakeSink) Event(e collector.Event)                   { s.events = append(s.events, e) }
func (s *fakeSink) LogLines(string, []collector.LogLine)      { s.other++ }
func (s *fakeSink) Inventory(inv collector.Inventory) {
	if err := inv.ValidateForIngest(time.Now()); err != nil {
		s.invalid = append(s.invalid, err)
	}
	s.inventories = append(s.inventories, inv)
}
func (s *fakeSink) AppendJob(j schema.Job) error {
	if err := j.ValidateForIngest(time.Now()); err != nil {
		return err
	}
	s.jobs = append(s.jobs, j)
	return nil
}

func (s *fakeSink) lastInventory(t *testing.T) schema.Inventory {
	t.Helper()
	if len(s.inventories) == 0 {
		t.Fatal("no inventory published")
	}
	if len(s.invalid) > 0 {
		t.Fatalf("the hub would reject a published snapshot: %v", s.invalid)
	}
	return s.inventories[len(s.inventories)-1]
}

type env struct {
	root  string
	clock time.Time
	c     *Collector
}

func (e *env) boot(parts ...string) string {
	return filepath.Join(append([]string{e.root, "boot", "config", "plugins", "user.scripts"}, parts...)...)
}

func (e *env) tmp(parts ...string) string {
	return filepath.Join(append([]string{e.root, "tmp", "user.scripts"}, parts...)...)
}

// newEnv copies testdata/plugin into a temporary directory, fixes the modes
// and modification times git cannot carry, and returns a collector pointed
// at it.
func newEnv(t *testing.T) *env {
	t.Helper()
	root := filepath.Join(t.TempDir(), "host")
	if err := copyTree(filepath.Join("testdata", "plugin"), root); err != nil {
		t.Fatal(err)
	}
	e := &env{root: root, clock: at(2026, 12, 31, 21, 30, 0)}
	for _, dir := range []string{e.tmp(), e.tmp("running"), e.tmp("tmpScripts")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	touch(t, e.tmp("running", "sincronizar-musica"), at(2026, 12, 31, 21, 0, 1))
	touch(t, e.tmp("tmpScripts", "limpiar-papelera", "log.txt"), at(2026, 12, 31, 14, 10, 0))
	touch(t, e.tmp("tmpScripts", "rotar-registros", "log.txt"), at(2026, 12, 31, 4, 41, 0))
	e.c = newTestCollector(t, root, &e.clock)
	return e
}

func newTestCollector(t *testing.T, root string, clock *time.Time) *Collector {
	t.Helper()
	c := New()
	c.bootAnchor = filepath.Join(root, "boot")
	c.tmpAnchor = filepath.Join(root, "tmp")
	c.procRoot = filepath.Join(root, "proc")
	c.tmpOwner = uint32(os.Getuid())
	c.loc = cet
	c.now = func() time.Time { return *clock }
	if err := c.Init(context.Background(), collector.Config{CursorConfigKey: filepath.Join(t.TempDir(), "cursor.json")}, &collector.HostInfo{ID: testHost}); err != nil {
		t.Fatal(err)
	}
	return c
}

func touch(t *testing.T, path string, when time.Time) {
	t.Helper()
	if err := os.Chtimes(path, when, when); err != nil {
		t.Fatal(err)
	}
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
}

func (e *env) collect(t *testing.T) *fakeSink {
	t.Helper()
	sink := &fakeSink{}
	if err := e.c.Collect(context.Background(), sink); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return sink
}

func itemsByID(inv schema.Inventory) map[string]schema.InventoryItem {
	out := map[string]schema.InventoryItem{}
	for _, it := range inv.Items {
		out[it.ID] = it
	}
	return out
}

func utc(tm time.Time) string { return tm.UTC().Format(time.RFC3339) }

func TestCollect_FixtureInventory(t *testing.T) {
	e := newEnv(t)
	sink := e.collect(t)
	inv := sink.lastInventory(t)
	if inv.Kind != schema.InventoryUnraidUserScript || inv.HostID != testHost {
		t.Fatalf("inventory header = %+v", inv)
	}
	if err := inv.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(inv.Attrs) != 0 {
		t.Fatalf("header attrs = %v, want none", inv.Attrs)
	}
	got := itemsByID(inv)
	want := map[string]struct {
		name  string
		attrs schema.Labels
	}{
		"copia-fotos-nocturna": {"Copia nocturna de fotos", schema.Labels{
			"description": "Copia /mnt/user/fotos al disco externo", "schedule_kind": "cron", "schedule": "0 2 * * *",
			"next_expected":   utc(at(2027, 1, 1, 2, 0, 0)),
			"last_started_at": utc(at(2026, 12, 31, 2, 0, 1)), "last_finished_at": utc(at(2026, 12, 31, 2, 3, 58)), "last_status": "unknown",
		}},
		"sincronizar-musica": {"Sincronizar musica", schema.Labels{
			"description": "Sincroniza la biblioteca de musica", "schedule_kind": "cron", "schedule": "0 15,21 * * *",
			"next_expected": utc(at(2027, 1, 1, 15, 0, 0)), "running_since": utc(at(2026, 12, 31, 21, 0, 1)),
			"last_started_at": utc(at(2026, 12, 31, 21, 0, 1)), "last_status": "running",
		}},
		"limpiar-papelera": {"limpiar-papelera", schema.Labels{
			"description": "Vacia las papeleras de los recursos compartidos", "schedule_kind": "hourly",
			"last_started_at": utc(at(2026, 12, 31, 14, 0, 1)), "last_finished_at": utc(at(2026, 12, 31, 14, 10, 0)), "last_status": "killed",
		}},
		"informe-semanal": {"Informe semanal", schema.Labels{
			"description": "Envia el informe semanal", "schedule_kind": "weekly",
			"requires_array_started": "true", "skips_during_parity": "true",
		}},
		"rotar-registros":     {"rotar-registros", schema.Labels{"schedule_kind": "daily", "last_started_at": utc(at(2026, 12, 31, 4, 40, 3))}},
		"resumen-mensual":     {"resumen-mensual", schema.Labels{"schedule_kind": "monthly"}},
		"montar-discos-extra": {"montar-discos-extra", schema.Labels{"schedule_kind": "array_start"}},
		"parar-contenedores":  {"parar-contenedores", schema.Labels{"schedule_kind": "array_stop"}},
		"preparar-cache":      {"preparar-cache", schema.Labels{"schedule_kind": "first_array_start"}},
		"prueba-desactivada":  {"prueba-desactivada", schema.Labels{"schedule_kind": "disabled"}},
		"solo-primer-plano":   {"Solo en primer plano", schema.Labels{"schedule_kind": "manual_only", "foreground_only": "true"}},
		"sin-programar":       {"sin-programar", schema.Labels{"schedule_kind": "manual_only"}},
		"expresion-rara":      {"expresion-rara", schema.Labels{"schedule_kind": "cron", "schedule": "0 0 L * *"}},
	}
	if len(got) != len(want) {
		ids := make([]string, 0, len(got))
		for id := range got {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		t.Fatalf("items = %v, want %d (notas-sueltas has no script file)", ids, len(want))
	}
	for id, w := range want {
		it, ok := got[id]
		if !ok {
			t.Errorf("missing item %q", id)
			continue
		}
		if it.Name != w.name {
			t.Errorf("%s: name = %q, want %q", id, it.Name, w.name)
		}
		w.attrs["source"] = "unraid_user_scripts"
		if !equalLabels(it.Attrs, w.attrs) {
			t.Errorf("%s: attrs =\n  %v\nwant\n  %v", id, it.Attrs, w.attrs)
		}
	}
}

func equalLabels(a, b schema.Labels) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// allowedJobFields is ADR-0034 section 3's Job list plus the two envelope
// fields every Job must carry to validate (host_id, schema).
var allowedJobFields = map[string]bool{
	"id": true, "job_name": true, "trigger": true, "started_at": true, "finished_at": true,
	"status": true, "exit_code": true, "finished_at_approximate": true, "host_id": true, "schema": true,
}

// TestCollect_OnlyTheClosedFieldListLeavesTheHost fails when any field outside
// ADR-0034 section 3's closed list reaches the sink, and when any canary
// (script body, argumentDefault, log output, paths, PIDs, raw schedule.json)
// does.
func TestCollect_OnlyTheClosedFieldListLeavesTheHost(t *testing.T) {
	e := newEnv(t)
	sinks := []*fakeSink{e.collect(t)}
	e.clock = e.clock.Add(time.Minute)
	sinks = append(sinks, e.collect(t))

	for _, sink := range sinks {
		if sink.other != 0 {
			t.Fatalf("collector emitted %d metrics or log lines; it may only emit the inventory, jobs and its read-failure event", sink.other)
		}
		for _, inv := range sink.inventories {
			for k := range inv.Attrs {
				if k != schema.UserScriptsHeaderDegraded {
					t.Errorf("header attribute %q is outside the closed list", k)
				}
			}
			for _, it := range inv.Items {
				for k := range it.Attrs {
					if !schema.UserScriptItemAttrs[k] {
						t.Errorf("item %q: attribute %q is outside the closed list", it.ID, k)
					}
				}
			}
		}
		for _, j := range sink.jobs {
			raw, _ := json.Marshal(j)
			var fields map[string]any
			_ = json.Unmarshal(raw, &fields)
			for k := range fields {
				// schema.Job's NextExpected is a struct time that
				// encoding/json cannot omit: its zero value carries nothing,
				// and the wire format (proto) does not send it.
				if k == "next_expected" && j.NextExpected.IsZero() {
					continue
				}
				if !allowedJobFields[k] {
					t.Errorf("job %s: field %q is outside the closed list", j.ID, k)
				}
			}
			if j.ExitCode != nil {
				t.Errorf("job %s: exit code %d; this source never observes one", j.ID, *j.ExitCode)
			}
			if j.Trigger != schema.TriggerUnraidUserScripts {
				t.Errorf("job %s: trigger %q", j.ID, j.Trigger)
			}
		}
		wire, _ := json.Marshal(struct {
			I []schema.Inventory
			J []schema.Job
			E []schema.Event
		}{sink.inventories, sink.jobs, sink.events})
		for _, canary := range append(canaries, e.root) {
			if strings.Contains(string(wire), canary) {
				t.Errorf("%q reached the sink", canary)
			}
		}
	}
}

func jobsByName(jobs []schema.Job) map[string][]schema.Job {
	out := map[string][]schema.Job{}
	for _, j := range jobs {
		out[j.JobName] = append(out[j.JobName], j)
	}
	return out
}

func TestCollect_RunsBecomeJobs(t *testing.T) {
	e := newEnv(t)
	first := jobsByName(e.collect(t).jobs)

	copia := first["copia-fotos-nocturna"]
	if len(copia) != 2 {
		t.Fatalf("copia-fotos-nocturna jobs = %+v, want the two finished runs", copia)
	}
	for i, want := range [][2]time.Time{{at(2026, 12, 30, 2, 0, 1), at(2026, 12, 30, 2, 4, 31)}, {at(2026, 12, 31, 2, 0, 1), at(2026, 12, 31, 2, 3, 58)}} {
		j := copia[i]
		if j.Status != schema.JobUnknown || !j.StartedAt.Equal(want[0]) || !j.FinishedAt.Equal(want[1]) || j.FinishedAtApproximate {
			t.Errorf("finished run %d = %+v, want unknown %s..%s", i, j, want[0], want[1])
		}
	}

	if got := first["sincronizar-musica"]; len(got) != 1 || got[0].Status != schema.JobRunning || !got[0].FinishedAt.IsZero() || !got[0].StartedAt.Equal(at(2026, 12, 31, 21, 0, 1)) {
		t.Errorf("running run = %+v", got)
	}
	if got := first["limpiar-papelera"]; len(got) != 1 || got[0].Status != schema.JobKilled || !got[0].FinishedAt.Equal(at(2026, 12, 31, 14, 10, 0)) || !got[0].FinishedAtApproximate {
		t.Errorf("aborted run = %+v, want killed at the log's mtime, approximate", got)
	}
	// An open run with no live process is only closed once it is seen in two
	// consecutive cycles: the plugin writes "Script Starting" a moment before
	// it creates the running marker.
	if got := first["rotar-registros"]; len(got) != 0 {
		t.Errorf("open run emitted on first sight: %+v", got)
	}

	e.clock = e.clock.Add(time.Minute)
	second := e.collect(t)
	again := jobsByName(second.jobs)
	if got := again["rotar-registros"]; len(got) != 1 || got[0].Status != schema.JobUnknown || !got[0].FinishedAt.IsZero() || got[0].DurationSecond != 0 {
		t.Errorf("interrupted run = %+v, want unknown without finished_at", got)
	}
	if it := itemsByID(second.lastInventory(t))["rotar-registros"]; it.Attrs["last_status"] != "unknown" {
		t.Errorf("rotar-registros last_status = %q after the run was closed", it.Attrs["last_status"])
	}
	for _, name := range []string{"copia-fotos-nocturna", "limpiar-papelera", "sincronizar-musica"} {
		if got := again[name]; len(got) != 0 {
			t.Errorf("%s re-emitted on an unchanged log: %+v", name, got)
		}
	}
}

func TestCollect_RunningRunClosesWithTheSameID(t *testing.T) {
	e := newEnv(t)
	running := jobsByName(e.collect(t).jobs)["sincronizar-musica"][0]

	log := e.tmp("tmpScripts", "sincronizar-musica", "log.txt")
	appendFile(t, log, "hecho\nScript Finished Dec 31, 2026  21:40.12\n")
	if err := os.Remove(e.tmp("running", "sincronizar-musica")); err != nil {
		t.Fatal(err)
	}
	e.clock = at(2026, 12, 31, 21, 41, 0)
	got := jobsByName(e.collect(t).jobs)["sincronizar-musica"]
	if len(got) != 1 || got[0].ID != running.ID || got[0].Status != schema.JobUnknown || !got[0].FinishedAt.Equal(at(2026, 12, 31, 21, 40, 12)) {
		t.Fatalf("closed run = %+v, want the running job %s closed as unknown", got, running.ID)
	}
}

func appendFile(t *testing.T, path, text string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(text); err != nil {
		t.Fatal(err)
	}
}

// The cursor survives an agent restart: the same log read by a new process
// does not emit its runs again.
func TestCollect_CursorSurvivesRestart(t *testing.T) {
	e := newEnv(t)
	cursor := filepath.Join(t.TempDir(), "cursor.json")
	e.c.cursorPath = cursor
	if n := len(e.collect(t).jobs); n == 0 {
		t.Fatal("no jobs on first run")
	}
	restarted := newTestCollector(t, e.root, &e.clock)
	restarted.cursorPath = cursor
	e.c = restarted
	for _, j := range e.collect(t).jobs {
		if j.JobName != "rotar-registros" && j.JobName != "sincronizar-musica" {
			t.Errorf("re-emitted after restart: %+v", j)
		}
	}
}

func TestCollect_JobIDsAreDeterministic(t *testing.T) {
	a, b := newEnv(t), newEnv(t)
	ja, jb := a.collect(t).jobs, b.collect(t).jobs
	if len(ja) != len(jb) || len(ja) == 0 {
		t.Fatalf("jobs: %d vs %d", len(ja), len(jb))
	}
	for i := range ja {
		if ja[i].ID != jb[i].ID {
			t.Fatalf("job %d: %s vs %s", i, ja[i].ID, jb[i].ID)
		}
	}
}

func TestCollect_RunningMarkerWithoutLiveProcessIsUnverified(t *testing.T) {
	e := newEnv(t)
	if err := os.RemoveAll(filepath.Join(e.root, "proc", "4242")); err != nil {
		t.Fatal(err)
	}
	it := itemsByID(e.collect(t).lastInventory(t))["sincronizar-musica"]
	if it.Attrs["running_unverified"] != "true" || it.Attrs["running_since"] != "" || it.Attrs["last_status"] == "running" {
		t.Fatalf("orphan marker: attrs = %v", it.Attrs)
	}
}

func TestCollect_RunningMarkerForAnotherProgramIsUnverified(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(filepath.Join(e.root, "proc", "4242", "cmdline"), []byte("/usr/bin/sleep\x00600\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	it := itemsByID(e.collect(t).lastInventory(t))["sincronizar-musica"]
	if it.Attrs["running_unverified"] != "true" || it.Attrs["running_since"] != "" {
		t.Fatalf("reused PID: attrs = %v", it.Attrs)
	}
}

func TestCollect_NoScriptsIsAVerifiedZero(t *testing.T) {
	e := newEnv(t)
	if err := os.RemoveAll(e.boot("scripts")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(e.boot("scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	sink := e.collect(t)
	inv := sink.lastInventory(t)
	if len(inv.Items) != 0 || len(sink.events) != 0 {
		t.Fatalf("empty scripts dir: items=%v events=%v", inv.Items, sink.events)
	}
}

// Plugin not installed on this host's boot device, or its scripts directory
// gone: a read failure, never an empty snapshot that would erase the
// previous one on the hub.
func TestCollect_UnreadableScriptsDirPublishesNothing(t *testing.T) {
	e := newEnv(t)
	first := e.collect(t)
	if len(first.inventories) != 1 {
		t.Fatal("no first snapshot")
	}
	if err := os.RemoveAll(e.boot()); err != nil {
		t.Fatal(err)
	}
	e.clock = e.clock.Add(time.Minute)
	sink := e.collect(t)
	if len(sink.inventories) != 0 {
		t.Fatalf("published %d snapshots after a failed read", len(sink.inventories))
	}
	if len(sink.events) != 1 || sink.events[0].Type != schema.UserScriptsReadFailedEventType || sink.events[0].Attrs["reason"] != schema.UserScriptsReadFailedMissing {
		t.Fatalf("events = %+v", sink.events)
	}
	if err := sink.events[0].Validate(); err != nil {
		t.Fatal(err)
	}
	for k := range sink.events[0].Attrs {
		if k != "reason" {
			t.Errorf("event attribute %q", k)
		}
	}
	// Not repeated every cycle, only as a reminder.
	e.clock = e.clock.Add(time.Minute)
	if n := len(e.collect(t).events); n != 0 {
		t.Fatalf("event repeated on the next cycle (%d)", n)
	}
	e.clock = e.clock.Add(republishInterval)
	if n := len(e.collect(t).events); n != 1 {
		t.Fatalf("no reminder after %s (%d)", republishInterval, n)
	}
}

func TestCollect_UnreadableScriptsDirBecauseOfASymlink(t *testing.T) {
	e := newEnv(t)
	real := filepath.Join(e.root, "elsewhere")
	if err := os.Rename(e.boot("scripts"), real); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, e.boot("scripts")); err != nil {
		t.Fatal(err)
	}
	sink := e.collect(t)
	if len(sink.inventories) != 0 || len(sink.events) != 1 || sink.events[0].Attrs["reason"] != schema.UserScriptsReadFailedUnreadable {
		t.Fatalf("symlinked scripts dir: inventories=%d events=%+v", len(sink.inventories), sink.events)
	}
}

func TestCollect_UnreadableFolderIsMarkedNotOmitted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 directory")
	}
	e := newEnv(t)
	dir := e.boot("scripts", "resumen-mensual")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	got := itemsByID(e.collect(t).lastInventory(t))
	it, ok := got["resumen-mensual"]
	if !ok || it.Attrs["unreadable"] != "true" {
		t.Fatalf("unreadable folder: %+v (present %v)", it, ok)
	}
	if got["copia-fotos-nocturna"].Attrs["unreadable"] != "" {
		t.Fatal("other scripts marked unreadable")
	}
}

func TestCollect_SymlinkedComponentsAreNeverFollowed(t *testing.T) {
	t.Run("script folder", func(t *testing.T) {
		e := newEnv(t)
		target := filepath.Join(e.root, "outside")
		if err := os.Rename(e.boot("scripts", "resumen-mensual"), target); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, e.boot("scripts", "resumen-mensual")); err != nil {
			t.Fatal(err)
		}
		it := itemsByID(e.collect(t).lastInventory(t))["resumen-mensual"]
		if it.Attrs["unreadable"] != "true" || it.Attrs["schedule_kind"] != "" {
			t.Fatalf("symlinked folder: %v", it.Attrs)
		}
	})
	t.Run("script file", func(t *testing.T) {
		e := newEnv(t)
		secret := filepath.Join(e.root, "secret")
		if err := os.WriteFile(secret, []byte("#name=leaked-canary\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		path := e.boot("scripts", "sin-programar", "script")
		_ = os.Remove(path)
		if err := os.Symlink(secret, path); err != nil {
			t.Fatal(err)
		}
		sink := e.collect(t)
		it := itemsByID(sink.lastInventory(t))["sin-programar"]
		if it.Attrs["unreadable"] != "true" || strings.Contains(it.Name, "leaked") {
			t.Fatalf("symlinked script file: %+v", it)
		}
	})
	t.Run("log folder under /tmp", func(t *testing.T) {
		e := newEnv(t)
		other := filepath.Join(e.root, "planted")
		if err := os.MkdirAll(other, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(other, "log.txt"), []byte("Script Starting Dec 31, 2026  03:00.00\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.RemoveAll(e.tmp("tmpScripts", "rotar-registros")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(other, e.tmp("tmpScripts", "rotar-registros")); err != nil {
			t.Fatal(err)
		}
		sink := e.collect(t)
		it := itemsByID(sink.lastInventory(t))["rotar-registros"]
		if it.Attrs["unreadable"] != "true" || it.Attrs["last_started_at"] != "" {
			t.Fatalf("symlinked log folder: %v", it.Attrs)
		}
		if len(jobsByName(sink.jobs)["rotar-registros"]) != 0 {
			t.Fatal("a planted log produced a job")
		}
	})
	t.Run("/tmp/user.scripts itself", func(t *testing.T) {
		e := newEnv(t)
		moved := filepath.Join(e.root, "moved")
		if err := os.Rename(e.tmp(), moved); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(moved, e.tmp()); err != nil {
			t.Fatal(err)
		}
		sink := e.collect(t)
		if len(sink.jobs) != 0 {
			t.Fatalf("jobs through a symlinked /tmp/user.scripts: %+v", sink.jobs)
		}
		it := itemsByID(sink.lastInventory(t))["copia-fotos-nocturna"]
		if it.Attrs["unreadable"] != "true" || it.Attrs["schedule_kind"] != "cron" {
			t.Fatalf("entry behind a symlinked tmp dir: %v", it.Attrs)
		}
	})
}

func TestCollect_TmpDirectoriesWritableByOthersAreNotRead(t *testing.T) {
	e := newEnv(t)
	dir := e.tmp("tmpScripts", "copia-fotos-nocturna")
	if err := os.Chmod(dir, 0o777); err != nil {
		t.Fatal(err)
	}
	sink := e.collect(t)
	if got := jobsByName(sink.jobs)["copia-fotos-nocturna"]; len(got) != 0 {
		t.Fatalf("read a log from a world-writable directory: %+v", got)
	}
	if it := itemsByID(sink.lastInventory(t))["copia-fotos-nocturna"]; it.Attrs["unreadable"] != "true" {
		t.Fatalf("attrs = %v", it.Attrs)
	}
}

func TestCollect_TmpDirectoryOwnedBySomeoneElseIsNotRead(t *testing.T) {
	e := newEnv(t)
	e.c.tmpOwner = uint32(os.Getuid()) + 1
	sink := e.collect(t)
	if len(sink.jobs) != 0 {
		t.Fatalf("read logs under a directory not owned by the expected user: %+v", sink.jobs)
	}
}

func TestCollect_UnreadableScheduleJSON(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(e.boot("schedule.json"), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	for id, it := range itemsByID(e.collect(t).lastInventory(t)) {
		if id == "solo-primer-plano" {
			continue // foregroundOnly: manual only whatever the schedule says
		}
		if it.Attrs["schedule_unreadable"] != "true" || it.Attrs["schedule_kind"] != "" || it.Attrs["next_expected"] != "" {
			t.Errorf("%s: attrs = %v, want schedule unreadable and no kind", id, it.Attrs)
		}
	}
}

func TestCollect_MissingScheduleJSONIsNoEntry(t *testing.T) {
	e := newEnv(t)
	if err := os.Remove(e.boot("schedule.json")); err != nil {
		t.Fatal(err)
	}
	for id, it := range itemsByID(e.collect(t).lastInventory(t)) {
		if it.Attrs["schedule_kind"] != "manual_only" || it.Attrs["schedule_unreadable"] != "" {
			t.Errorf("%s: attrs = %v, want manual_only", id, it.Attrs)
		}
	}
}

func TestCollect_CustomExpressionWithForbiddenCharacters(t *testing.T) {
	e := newEnv(t)
	data, _ := os.ReadFile(e.boot("schedule.json"))
	data = []byte(strings.Replace(string(data), `"0 0 L * *"`, `"@daily; touch \/tmp\/x"`, 1))
	if err := os.WriteFile(e.boot("schedule.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	it := itemsByID(e.collect(t).lastInventory(t))["expresion-rara"]
	if it.Attrs["schedule"] != "" || it.Attrs["schedule_unreadable"] != "true" || it.Attrs["schedule_kind"] != "cron" {
		t.Fatalf("attrs = %v", it.Attrs)
	}
}

func TestCollect_NamesAndDescriptionsAreSanitised(t *testing.T) {
	e := newEnv(t)
	dir := e.boot("scripts", "resumen-mensual")
	long := strings.Repeat("ñ", 300)
	if err := os.WriteFile(filepath.Join(dir, "description"), []byte("línea uno\nlínea dos\x1b[31m <b>negrita</b><br>\u202e\u2028"+long), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "name"), []byte(strings.Repeat("n", 200)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	it := itemsByID(e.collect(t).lastInventory(t))["resumen-mensual"]
	desc := it.Attrs["description"]
	if !strings.HasPrefix(desc, "línea uno línea dos[31m <b>negrita</b><br>ñ") {
		t.Errorf("description = %q", desc)
	}
	if n := len([]rune(desc)); n != schema.UserScriptMaxDescriptionRunes {
		t.Errorf("description has %d runes, want %d", n, schema.UserScriptMaxDescriptionRunes)
	}
	if n := len([]rune(it.Name)); n != schema.UserScriptMaxNameRunes {
		t.Errorf("name has %d runes", n)
	}
}

func TestCollect_CollidingFolderNames(t *testing.T) {
	e := newEnv(t)
	for _, folder := range []string{"copia\u200efotos", "copiafotos"} {
		dir := e.boot("scripts", folder)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "script"), []byte("#!/bin/bash\n#name="+folder+"\necho\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inv := e.collect(t).lastInventory(t)
	n := 0
	for _, it := range inv.Items {
		if it.ID == "copiafotos" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d items with id copiafotos, want exactly one", n)
	}
	if inv.Attrs[schema.UserScriptsHeaderDegraded] != schema.UserScriptsDegradedIDCollision {
		t.Fatalf("header = %v", inv.Attrs)
	}
}

func TestCollect_TooManyScripts(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < maxScripts; i++ {
		dir := e.boot("scripts", "extra-"+pad(i))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "script"), []byte("#!/bin/bash\necho\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	inv := e.collect(t).lastInventory(t)
	if len(inv.Items) != maxScripts || inv.Attrs[schema.UserScriptsHeaderDegraded] != schema.UserScriptsDegradedTooManyScripts {
		t.Fatalf("items=%d header=%v", len(inv.Items), inv.Attrs)
	}
}

func pad(i int) string { return fmt.Sprintf("%03d", i) }

// Only the last 64 KiB of a log are read: a marker further back is not seen.
func TestCollect_LogTailIsBounded(t *testing.T) {
	e := newEnv(t)
	log := e.tmp("tmpScripts", "copia-fotos-nocturna", "log.txt")
	var b strings.Builder
	b.WriteString("Script Starting Dec 29, 2026  02:00.01\n")
	for b.Len() < logTailBytes+1024 {
		b.WriteString("salida del script que no se guarda nunca\n")
	}
	b.WriteString("Script Finished Dec 29, 2026  02:09.00\nScript Starting Dec 31, 2026  02:00.01\nScript Finished Dec 31, 2026  02:03.58\n")
	if err := os.WriteFile(log, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got := jobsByName(e.collect(t).jobs)["copia-fotos-nocturna"]
	if len(got) != 1 || !got[0].StartedAt.Equal(at(2026, 12, 31, 2, 0, 1)) {
		t.Fatalf("jobs = %+v, want only the run inside the tail", got)
	}
}

// Each cycle only stats the files; a file is read again only when its size
// or mtime changed (ADR-0034 section 5).
func TestCollect_UnchangedFilesAreNotReread(t *testing.T) {
	e := newEnv(t)
	e.collect(t)
	before := e.c.reads
	e.clock = e.clock.Add(time.Minute)
	e.collect(t)
	// The running marker and its /proc/<pid>/cmdline are read every cycle to
	// verify the process is still alive; nothing else is.
	if got := e.c.reads - before; got != 2 {
		t.Fatalf("second cycle read %d files, want 2 (marker + cmdline)", got)
	}
	appendFile(t, e.tmp("tmpScripts", "copia-fotos-nocturna", "log.txt"), "Script Starting Jan 01, 2027  02:00.01\n")
	before = e.c.reads
	e.clock = e.clock.Add(time.Minute)
	e.collect(t)
	if got := e.c.reads - before; got != 3 {
		t.Fatalf("cycle after one log changed read %d files, want 3", got)
	}
}

func TestCollect_UnchangedSnapshotIsRepublishedEveryFiveMinutes(t *testing.T) {
	e := newEnv(t)
	if n := len(e.collect(t).inventories); n != 1 {
		t.Fatal("no first snapshot")
	}
	e.clock = e.clock.Add(time.Minute)
	e.collect(t) // closes rotar-registros: the snapshot changes
	e.clock = e.clock.Add(time.Minute)
	if n := len(e.collect(t).inventories); n != 0 {
		t.Fatalf("unchanged snapshot resent after a minute (%d)", n)
	}
	e.clock = e.clock.Add(republishInterval)
	if n := len(e.collect(t).inventories); n != 1 {
		t.Fatalf("unchanged snapshot not republished after %s", republishInterval)
	}
}

func TestCollectorContract(t *testing.T) {
	c := New()
	if c.Name() != "unraid_user_scripts" {
		t.Fatalf("Name = %q", c.Name())
	}
	req := c.Requires()
	if len(req) != 1 || req[0] != "jobs.unraid_user_scripts" {
		t.Fatalf("Requires = %v", req)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := newEnv(t)
	if err := e.c.Collect(ctx, &fakeSink{}); !errors.Is(err, context.Canceled) {
		t.Fatalf("Collect with a cancelled context = %v", err)
	}
}

// --- header: the bounded read of the script file ---

// strictReader serves data one Read at a time and fails the test if anything
// past limit is requested: it proves the header reader never reads ahead.
type strictReader struct {
	t     *testing.T
	data  []byte
	pos   int
	limit int
}

func (r *strictReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	if r.pos >= r.limit {
		r.t.Fatalf("read past the bound: offset %d, limit %d", r.pos, r.limit)
	}
	n := copy(p, r.data[r.pos:r.limit])
	r.pos += n
	return n, nil
}

func TestReadHeader_StopsAtTheFirstNonHeaderLine(t *testing.T) {
	head := "#!/bin/bash\r\n#name=Copia (nocturna)\n\n   \n<?php\n# comentario sin igual\n#description=Primera=segunda\n#argumentDefault=argument-canary\n"
	body := "echo body-canary-first-line\necho body-canary-never-read\n#name=spoofed\n"
	data := []byte(head + body)
	// The bound: the header plus the first byte of the first non-header line,
	// the byte that proves the header ended. ADR-0034 allows reading that
	// whole line; the reader does not even need to.
	bound := len(head) + 1
	r := &strictReader{t: t, data: data, limit: bound}
	h, err := readHeader(r)
	if err != nil {
		t.Fatal(err)
	}
	if r.pos != bound {
		t.Fatalf("consumed %d bytes, want %d", r.pos, bound)
	}
	if !h.ok || h.name != "Copia nocturna" || h.description != "Primera" {
		t.Fatalf("header = %+v", h)
	}
}

func TestReadHeader_LineStartingWithBlanksEndsTheHeader(t *testing.T) {
	in := "#name=a\n  #name=b\n"
	r := &strictReader{t: t, data: []byte(in), limit: len("#name=a\n  #")}
	h, err := readHeader(r)
	if err != nil || h.name != "a" {
		t.Fatalf("header = %+v, %v", h, err)
	}
}

func TestReadHeader_GetRawVariablesRules(t *testing.T) {
	cases := []struct {
		name, in string
		want     header
	}{
		{"last occurrence wins", "#name=a\n#name=b\nx\n", header{name: "b", ok: true}},
		{"every # removed and trimmed", "## name = Nombre \nx\n", header{name: " Nombre", ok: true}},
		{"parentheses removed", "#description=(entre) parentesis\nx\n", header{description: "entre parentesis", ok: true}},
		{"value between first and second =", "#description=a=b=c\nx\n", header{description: "a", ok: true}},
		{"booleans follow FILTER_VALIDATE_BOOLEAN", "#foregroundOnly=Yes\n#arrayStarted=on\n#noParity=1\nx\n", header{foregroundOnly: true, arrayStarted: true, noParity: true, ok: true}},
		{"false and garbage booleans", "#foregroundOnly=no\n#arrayStarted=maybe\n#noParity=\nx\n", header{ok: true}},
		{"spaces around a boolean", "#noParity=  TRUE \nx\n", header{noParity: true, ok: true}},
		{"other keys discarded", "#argumentDefault=s3cret\n#argumentDescription=d\n#clearLog=true\nx\n", header{ok: true}},
		{"header-only file", "#!/bin/bash\n#name=solo\n", header{name: "solo", ok: true}},
		{"empty file", "", header{ok: true}},
	}
	for _, tc := range cases {
		got, err := readHeader(strings.NewReader(tc.in))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.name, got, tc.want)
		}
	}
}

func TestReadHeader_SafetyCap(t *testing.T) {
	var b strings.Builder
	for i := 0; i < headerMaxLines+1; i++ {
		b.WriteString("#k=v\n")
	}
	b.WriteString("echo\n")
	if h, err := readHeader(strings.NewReader(b.String())); err != nil || h.ok {
		t.Fatalf("64+ header lines: %+v, %v; want header not readable", h, err)
	}
	long := "#name=" + strings.Repeat("x", headerMaxBytes) + "\necho\n"
	if h, err := readHeader(strings.NewReader(long)); err != nil || h.ok {
		t.Fatalf("8 KiB+ header: %+v, %v; want header not readable", h, err)
	}
}

// On the real file the header read leaves the offset right after the first
// byte of the first non-header line: nothing beyond it was read.
func TestReadHeaderFile_OffsetProvesTheBound(t *testing.T) {
	e := newEnv(t)
	path := e.boot("scripts", "informe-semanal", "script")
	data, _ := os.ReadFile(path)
	end := strings.Index(string(data), "/usr/local/bin/informe") + 1
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := readHeader(f); err != nil {
		t.Fatal(err)
	}
	off, _ := f.Seek(0, io.SeekCurrent)
	if int(off) != end {
		t.Fatalf("offset after the header read = %d, want %d", off, end)
	}
}

func TestParseMarker(t *testing.T) {
	cases := []struct {
		line string
		kind markerKind
		when time.Time
	}{
		{"Script Starting Dec 31, 2026  15:00.01", markerStart, at(2026, 12, 31, 15, 0, 1)},
		{"Script Finished Jan 02, 2027  03:04.05", markerFinish, at(2027, 1, 2, 3, 4, 5)},
		{"Execution was aborted by user", markerAbort, time.Time{}},
		{"Script Starting Dec 31, 2026 15:00.01", markerNone, time.Time{}},   // one space
		{"Script Starting Dec 31, 2026  15:00:01", markerNone, time.Time{}},  // colon before seconds
		{"Script Starting Dec 31, 2026  15:00.01 ", markerNone, time.Time{}}, // trailing text
		{"xScript Finished Dec 31, 2026  15:00.01", markerNone, time.Time{}},
		{"Script Starting Foo 31, 2026  15:00.01", markerNone, time.Time{}},
		{"Execution was aborted by user!", markerNone, time.Time{}},
		{"echo Script Starting Dec 31, 2026  15:00.01", markerNone, time.Time{}},
	}
	for _, tc := range cases {
		kind, when := parseMarker([]byte(tc.line), cet)
		if kind != tc.kind || !when.Equal(tc.when) {
			t.Errorf("parseMarker(%q) = %v %s, want %v %s", tc.line, kind, when, tc.kind, tc.when)
		}
	}
}

// A start marker later than the host clock plus the skew is dropped: it
// would become a Job started years ahead and the hub would anchor the
// script's next_expected on it (review of PR #206, S2). The real runs
// before it stay.
func TestCollect_StartMarkersFromTheFutureAreDropped(t *testing.T) {
	e := newEnv(t)
	log := e.tmp("tmpScripts", "copia-fotos-nocturna", "log.txt")
	appendFile(t, log, "Script Starting Dec 31, 2099  15:00.01\nScript Finished Dec 31, 2099  15:00.02\n")
	// Within the skew: a host a little ahead of itself is still believed.
	appendFile(t, log, "Script Starting Dec 31, 2026  21:33.00\nScript Finished Dec 31, 2026  21:34.00\n")
	sink := e.collect(t)
	for _, j := range sink.jobs {
		if j.StartedAt.Year() > 2026 {
			t.Fatalf("a run from the future was emitted: %+v", j)
		}
	}
	copia := jobsByName(sink.jobs)["copia-fotos-nocturna"]
	if len(copia) != 3 || !copia[2].StartedAt.Equal(at(2026, 12, 31, 21, 33, 0)) {
		t.Fatalf("copia-fotos-nocturna jobs = %+v, want the two fixture runs and the one within the skew", copia)
	}
	it := itemsByID(sink.lastInventory(t))["copia-fotos-nocturna"]
	if it.Attrs["last_started_at"] != utc(at(2026, 12, 31, 21, 33, 0)) {
		t.Fatalf("last_started_at = %q", it.Attrs["last_started_at"])
	}
	if next := it.Attrs["next_expected"]; next != "" && next > "2027-12-31" {
		t.Fatalf("next_expected anchored on the future marker: %q", next)
	}
}

func zoneData(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("/usr/share/zoneinfo", name))
	if err != nil {
		t.Skipf("no zoneinfo for %s on this machine: %v", name, err)
	}
	return data
}

// The host zone is read from /etc/localtime again whenever that file
// changes, and the markers already parsed are read again in the new zone;
// with the file missing the collector falls back to UTC, as Go does, and
// says so once (review of PR #206, S7).
func TestCollect_HostZoneIsReReadWhenItChanges(t *testing.T) {
	t.Setenv("TZ", "")
	os.Unsetenv("TZ")
	e := newEnv(t)
	localtime := filepath.Join(t.TempDir(), "localtime")
	if err := os.WriteFile(localtime, zoneData(t, "Europe/Madrid"), 0o644); err != nil {
		t.Fatal(err)
	}
	e.c.loc = nil
	e.c.zone = &zoneSource{path: localtime}

	start := func(sink *fakeSink) string {
		return itemsByID(sink.lastInventory(t))["copia-fotos-nocturna"].Attrs["last_started_at"]
	}
	// 02:00:01 on 31 December in Madrid (UTC+1) is 01:00:01 UTC.
	if got := start(e.collect(t)); got != "2026-12-31T01:00:01Z" {
		t.Fatalf("Madrid: last_started_at = %q", got)
	}

	if err := os.WriteFile(localtime, zoneData(t, "America/New_York"), 0o644); err != nil {
		t.Fatal(err)
	}
	touch(t, localtime, time.Now().Add(time.Hour))
	e.clock = e.clock.Add(time.Minute)
	// 02:00:01 in New York (UTC-5) is 07:00:01 UTC.
	if got := start(e.collect(t)); got != "2026-12-31T07:00:01Z" {
		t.Fatalf("after the zone changed: last_started_at = %q", got)
	}

	if err := os.Remove(localtime); err != nil {
		t.Fatal(err)
	}
	e.clock = e.clock.Add(time.Minute)
	if got := start(e.collect(t)); got != "2026-12-31T02:00:01Z" {
		t.Fatalf("without /etc/localtime: last_started_at = %q, want UTC", got)
	}
	if e.c.zone.warnings != 1 {
		t.Fatalf("missing zone file warned %d times, want once", e.c.zone.warnings)
	}
	e.clock = e.clock.Add(time.Minute)
	e.collect(t)
	if e.c.zone.warnings != 1 {
		t.Fatalf("missing zone file warned %d times after another cycle, want once", e.c.zone.warnings)
	}
}

// With TZ set, Go's local zone already follows it and the file is not read.
func TestZoneSource_TZWins(t *testing.T) {
	t.Setenv("TZ", "UTC")
	z := &zoneSource{path: filepath.Join(t.TempDir(), "absent")}
	loc, _ := z.current()
	if loc != time.Local || z.warnings != 0 {
		t.Fatalf("with TZ set: loc %v, warnings %d", loc, z.warnings)
	}
}

// An end read from a future marker is not believed: an abort followed by a
// 2099 start does not end in 2099, and a 2099 Finished leaves the end
// unknown.
func TestDropFutureRuns_EndsFromTheFuture(t *testing.T) {
	horizon := at(2026, 12, 31, 21, 35, 0)
	far := time.Date(2099, 12, 31, 15, 0, 1, 0, cet)
	runs := dropFutureRuns([]run{
		{start: at(2026, 12, 31, 20, 0, 0), aborted: true, closed: true, abortEnd: far},
		{start: at(2026, 12, 31, 21, 0, 0), closed: true, finish: far},
		{start: far, closed: true},
	}, horizon)
	if len(runs) != 2 {
		t.Fatalf("runs = %+v, want the future start dropped", runs)
	}
	if !runs[0].abortEnd.Equal(runs[0].start) || !runs[1].finish.IsZero() {
		t.Fatalf("future ends kept: %+v", runs)
	}
}
