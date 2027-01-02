package unraiduserscripts

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/schema"
)

// Budget evidence for ADR-0034 section 5, on SYNTHETIC trees only. These are
// not a measurement on a real Unraid host: the tree lives on this machine's
// file system (not rootfs/vfat), the names are invented and the logs are
// generated. The real-host measurement stays an open item of the ADR.

// writeSyntheticTree lays out n scripts the way the plugin does: a folder
// per script with a header, a name and a description file, one schedule.json
// entry each (cycling through the plugin's frequencies), a log per script
// in tmpScripts (every tenth one past the 64 KiB tail), and a running
// marker with a live plugin process for every twentieth.
func writeSyntheticTree(tb testing.TB, root string, n int) {
	tb.Helper()
	scripts := filepath.Join(root, "boot", "config", "plugins", "user.scripts", "scripts")
	tmp := filepath.Join(root, "tmp", "user.scripts")
	for _, dir := range []string{scripts, filepath.Join(tmp, "running"), filepath.Join(tmp, "tmpScripts"), filepath.Join(root, "proc")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			tb.Fatal(err)
		}
	}
	frequencies := []struct{ freq, custom string }{
		{"custom", "0 2 * * *"}, {"custom", "0 15,21 * * *"}, {"custom", "*/15 * * * 1-5"}, {"hourly", ""},
		{"daily", ""}, {"weekly", ""}, {"monthly", ""}, {"start", ""}, {"stop", ""}, {"disabled", ""},
	}
	schedule := map[string]map[string]string{}
	base := time.Date(2026, time.December, 1, 2, 0, 1, 0, time.Local)
	for i := 0; i < n; i++ {
		folder := fmt.Sprintf("tarea-sintetica-%03d", i)
		dir := filepath.Join(scripts, folder)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			tb.Fatal(err)
		}
		header := fmt.Sprintf("#!/bin/bash\n#name=Tarea sintética %d\n#description=Copia de prueba número %d hacia un disco inventado\n#arrayStarted=true\n#noParity=true\nrsync -a /mnt/user/ejemplo/ /mnt/disks/ejemplo/\n", i, i)
		mustWrite(tb, filepath.Join(dir, "script"), header+strings.Repeat("echo cuerpo\n", 200))
		mustWrite(tb, filepath.Join(dir, "name"), fmt.Sprintf("Tarea sintética %d", i))
		mustWrite(tb, filepath.Join(dir, "description"), fmt.Sprintf("Descripción inventada de la tarea %d", i))
		f := frequencies[i%len(frequencies)]
		key := "/boot/config/plugins/user.scripts/scripts/" + folder + "/script"
		schedule[key] = map[string]string{"script": key, "frequency": f.freq, "id": "schedule" + strconv.Itoa(i), "custom": f.custom}

		runs := 30
		if i%10 == 0 {
			runs = 1500 // well past the 64 KiB tail
		}
		var log strings.Builder
		for r := 0; r < runs; r++ {
			start := base.Add(time.Duration(r) * 30 * time.Minute)
			log.WriteString("Script Starting " + start.Format(markerLayout) + "\n")
			log.WriteString("sending incremental file list\n")
			log.WriteString("Script Finished " + start.Add(3*time.Minute).Format(markerLayout) + "\n")
		}
		logDir := filepath.Join(tmp, "tmpScripts", folder)
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			tb.Fatal(err)
		}
		mustWrite(tb, filepath.Join(logDir, "log.txt"), log.String())
		if i%20 == 0 {
			pid := strconv.Itoa(10000 + i)
			mustWrite(tb, filepath.Join(tmp, "running", folder), pid)
			if err := os.MkdirAll(filepath.Join(root, "proc", pid), 0o755); err != nil {
				tb.Fatal(err)
			}
			mustWrite(tb, filepath.Join(root, "proc", pid, "cmdline"), "/usr/bin/php\x00/usr/local/emhttp/plugins/user.scripts/startBackground.php\x00")
		}
	}
	data, err := json.Marshal(schedule)
	if err != nil {
		tb.Fatal(err)
	}
	mustWrite(tb, filepath.Join(root, "boot", "config", "plugins", "user.scripts", "schedule.json"), string(data))
}

func mustWrite(tb testing.TB, path, content string) {
	tb.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		tb.Fatal(err)
	}
}

func syntheticCollector(tb testing.TB, root string) *Collector {
	tb.Helper()
	c := New()
	c.bootAnchor = filepath.Join(root, "boot")
	c.tmpAnchor = filepath.Join(root, "tmp")
	c.procRoot = filepath.Join(root, "proc")
	c.tmpOwner = uint32(os.Getuid())
	if err := c.Init(context.Background(), collector.Config{CursorConfigKey: filepath.Join(tb.TempDir(), "cursor.json")}, &collector.HostInfo{ID: testHost}); err != nil {
		tb.Fatal(err)
	}
	return c
}

// discardSink keeps nothing, like the sink of the ADR-0029 measurement.
type discardSink struct{ inventories, jobs atomic.Int64 }

func (*discardSink) Gauge(string, float64, collector.Labels)   {}
func (*discardSink) Counter(string, float64, collector.Labels) {}
func (*discardSink) Event(collector.Event)                     {}
func (*discardSink) LogLines(string, []collector.LogLine)      {}
func (s *discardSink) Inventory(collector.Inventory)           { s.inventories.Add(1) }
func (s *discardSink) AppendJob(schema.Job) error              { s.jobs.Add(1); return nil }

func TestSyntheticTreeIsComplete(t *testing.T) {
	root := t.TempDir()
	writeSyntheticTree(t, root, 50)
	c := syntheticCollector(t, root)
	sink := &fakeSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	inv := sink.lastInventory(t)
	if len(inv.Items) != 50 || inv.Attrs[schema.UserScriptsHeaderDegraded] != "" {
		t.Fatalf("items = %d, degraded = %q; want 50 and none", len(inv.Items), inv.Attrs[schema.UserScriptsHeaderDegraded])
	}
	if len(sink.jobs) == 0 {
		t.Fatal("no job from the synthetic logs")
	}
}

// BenchmarkCollectSynthetic is one steady-state cycle (nothing changed
// since the last one: stat only) on 50 and 200 synthetic scripts
// (go test -run '^$' -bench CollectSynthetic -benchmem).
func BenchmarkCollectSynthetic(b *testing.B) {
	for _, n := range []int{50, 200} {
		b.Run(fmt.Sprintf("scripts=%d", n), func(b *testing.B) {
			root := b.TempDir()
			writeSyntheticTree(b, root, n)
			c := syntheticCollector(b, root)
			sink := &discardSink{}
			if err := c.Collect(context.Background(), sink); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := c.Collect(context.Background(), sink); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkCollectSyntheticColdStart is the first cycle after a start (or
// after every file changed): every header, name, description and log tail
// is read.
func BenchmarkCollectSyntheticColdStart(b *testing.B) {
	for _, n := range []int{50, 200} {
		b.Run(fmt.Sprintf("scripts=%d", n), func(b *testing.B) {
			root := b.TempDir()
			writeSyntheticTree(b, root, n)
			sink := &discardSink{}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				c := syntheticCollector(b, root)
				b.StartTimer()
				if err := c.Collect(context.Background(), sink); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// TestBudgetSyntheticTree applies the ADR-0024/ADR-0029 method to this
// collector alone: the real ADR-0007 runtime, a discarding sink, CPU from
// /proc/self/stat as (cpu_end - cpu_start) / wall time, RSS from
// /proc/self/status sampled every second. One size per process, so the two
// sizes do not share a heap:
//
//	BITACORA_UNRAID_US_BUDGET=50 go test -run TestBudgetSyntheticTree -v -count=1 ./internal/collector/unraiduserscripts/
//
// BITACORA_UNRAID_US_BUDGET_CADENCE (default 10s, as ADR-0029's fast row)
// and BITACORA_UNRAID_US_BUDGET_WINDOW (default 120s) override the timing.
// The cost at the production cadence (60 s) is the per-cycle CPU divided by
// 60 s. Synthetic tree, not a real Unraid host.
func TestBudgetSyntheticTree(t *testing.T) {
	n, err := strconv.Atoi(os.Getenv("BITACORA_UNRAID_US_BUDGET"))
	if err != nil || n <= 0 {
		t.Skip("set BITACORA_UNRAID_US_BUDGET=<scripts> to measure")
	}
	cadence := envDuration(t, "BITACORA_UNRAID_US_BUDGET_CADENCE", 10*time.Second)
	window := envDuration(t, "BITACORA_UNRAID_US_BUDGET_WINDOW", 120*time.Second)

	root := t.TempDir()
	writeSyntheticTree(t, root, n)
	runtime.GC()
	rssBefore := procRSS(t)

	c := syntheticCollector(t, root)
	counting := &countingCollector{Collector: c}
	sink := &discardSink{}
	rt := &collector.Runtime{Sink: sink}
	cpuStart, wallStart := procCPU(t), time.Now()
	rt.Start(context.Background(), []collector.Registration{{Collector: counting, Interval: cadence, Timeout: Timeout}})
	peak := rssBefore
	deadline := time.NewTimer(window)
	tick := time.NewTicker(time.Second)
sample:
	for {
		select {
		case <-deadline.C:
			break sample
		case <-tick.C:
			if rss := procRSS(t); rss > peak {
				peak = rss
			}
		}
	}
	tick.Stop()
	cpu, wall := procCPU(t)-cpuStart, time.Since(wallStart)
	rt.Close()
	rssEnd := procRSS(t)
	if rssEnd > peak {
		peak = rssEnd
	}
	cycles := counting.calls.Load()
	if cycles == 0 {
		t.Fatal("no cycle ran")
	}
	perCycle := cpu / time.Duration(cycles)
	t.Logf("SYNTHETIC tree (not a real Unraid host): %d scripts, cadence %s, window %s, %d cycles, %d inventories, %d jobs",
		n, cadence, wall.Round(time.Second), cycles, sink.inventories.Load(), sink.jobs.Load())
	t.Logf("process CPU %.3f %% of a core (%s); per cycle %s; at the 60 s cadence %.4f %% of a core",
		100*cpu.Seconds()/wall.Seconds(), cpu, perCycle, 100*perCycle.Seconds()/60)
	t.Logf("RSS before collector %.2f MiB, end %.2f MiB, peak %.2f MiB, added at peak %.2f MiB",
		mib(rssBefore), mib(rssEnd), mib(peak), mib(peak-rssBefore))
}

type countingCollector struct {
	*Collector
	calls atomic.Int64
}

func (c *countingCollector) Collect(ctx context.Context, sink collector.Sink) error {
	c.calls.Add(1)
	return c.Collector.Collect(ctx, sink)
}

func envDuration(t *testing.T, key string, def time.Duration) time.Duration {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return def
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return d
}

func mib(bytes int64) float64 { return float64(bytes) / (1 << 20) }

// procRSS is VmRSS of this process, in bytes.
func procRSS(t *testing.T) int64 {
	t.Helper()
	f, err := os.Open("/proc/self/status")
	if err != nil {
		t.Skip(err)
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		if rest, ok := strings.CutPrefix(s.Text(), "VmRSS:"); ok {
			kb, err := strconv.ParseInt(strings.Fields(rest)[0], 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return kb * 1024
		}
	}
	t.Fatal("no VmRSS in /proc/self/status")
	return 0
}

// procCPU is utime + stime of this process (clock ticks at 100 Hz, the
// Linux USER_HZ).
func procCPU(t *testing.T) time.Duration {
	t.Helper()
	data, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		t.Skip(err)
	}
	// Fields after the command name, which is in parentheses and may hold
	// spaces: utime and stime are fields 14 and 15 of the whole line.
	fields := strings.Fields(string(data[strings.LastIndexByte(string(data), ')')+1:]))
	utime, err1 := strconv.ParseInt(fields[11], 10, 64)
	stime, err2 := strconv.ParseInt(fields[12], 10, 64)
	if err1 != nil || err2 != nil {
		t.Fatalf("parse /proc/self/stat: %v %v", err1, err2)
	}
	return time.Duration(utime+stime) * 10 * time.Millisecond
}

// TestEmittedRunsAreNotRetained pins the memory side of the budget: once a
// run's Job reached the sink, the collector keeps only what later cycles
// need (the runs from the cursor on, and always the last one), not the
// hundreds of runs a 64 KiB log tail can hold.
func TestEmittedRunsAreNotRetained(t *testing.T) {
	root := t.TempDir()
	writeSyntheticTree(t, root, 1) // folder 000 has a log past the 64 KiB tail
	c := syntheticCollector(t, root)
	sink := &fakeSink{}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	emitted := len(sink.jobs)
	if emitted < 100 {
		t.Fatalf("emitted %d jobs; the fixture should give hundreds", emitted)
	}
	e := c.entries["tarea-sintetica-000"]
	if e == nil || len(e.runs) != 1 {
		t.Fatalf("retained runs = %v; want only the last one", func() int {
			if e == nil {
				return -1
			}
			return len(e.runs)
		}())
	}
	if err := c.Collect(context.Background(), sink); err != nil {
		t.Fatal(err)
	}
	if len(sink.jobs) != emitted {
		t.Fatalf("second cycle emitted %d more jobs; want none", len(sink.jobs)-emitted)
	}
	if inv := sink.lastInventory(t); inv.Items[0].Attrs[schema.UserScriptAttrLastStartedAt] == "" {
		t.Fatal("the last run is no longer reported after trimming")
	}
}
