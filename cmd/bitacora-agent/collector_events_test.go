package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/collector/cpu"
	"github.com/bitacora-dev/bitacora/internal/collector/diskio"
	"github.com/bitacora-dev/bitacora/internal/collector/memory"
)

// concurrentSink records events from the runtime's goroutines and can make
// every metric emission take a fixed time, the way a WAL that fsyncs each
// item does on a host whose disks are saturated.
type concurrentSink struct {
	perEmission time.Duration

	mu     sync.Mutex
	events []collector.Event
}

func (s *concurrentSink) emit() {
	if s.perEmission > 0 {
		time.Sleep(s.perEmission)
	}
}

func (s *concurrentSink) Gauge(string, float64, collector.Labels)   { s.emit() }
func (s *concurrentSink) Counter(string, float64, collector.Labels) { s.emit() }
func (s *concurrentSink) LogLines(string, []collector.LogLine)      {}
func (s *concurrentSink) Inventory(collector.Inventory)             {}
func (s *concurrentSink) Event(e collector.Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, e)
}

func (s *concurrentSink) eventsOfType(eventType string) []collector.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []collector.Event
	for _, e := range s.events {
		if e.Type == eventType {
			out = append(out, e)
		}
	}
	return out
}

type lockedLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *lockedLog) Printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *lockedLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}

type failingCollector struct{ name string }

func (c failingCollector) Name() string                   { return c.name }
func (failingCollector) Requires() []collector.Capability { return nil }
func (failingCollector) Init(context.Context, collector.Config, *collector.HostInfo) error {
	return nil
}
func (failingCollector) Collect(context.Context, collector.Sink) error {
	return errors.New("source unreadable")
}
func (failingCollector) Close() error { return nil }

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The incident: main built collector.Runtime{} and only ever set Sink, so a
// collector that failed or was disabled at runtime left no trace anywhere.
func TestStartCollectors_RuntimeFailuresReachTheJournalAndTheHub(t *testing.T) {
	sink := &concurrentSink{}
	log := &lockedLog{}
	var rt collector.Runtime

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startCollectors(ctx, &rt, []collector.Registration{{
		Collector: failingCollector{name: "cpu"},
		Interval:  10 * time.Millisecond,
		Timeout:   5 * time.Millisecond,
	}}, sink, "host-quarry-01", log.Printf)
	defer rt.Close()

	if rt.Events == nil {
		t.Fatal("startCollectors left Runtime.Events nil: runtime failures would be reported nowhere")
	}
	if rt.Sink == nil {
		t.Fatal("startCollectors left Runtime.Sink nil")
	}
	waitUntil(t, "a failing event", func() bool {
		return len(sink.eventsOfType(collector.FailingEventType)) > 0
	})
	got := sink.eventsOfType(collector.FailingEventType)[0]
	if got.HostID != "host-quarry-01" || got.Attrs["collector"] != "cpu" {
		t.Fatalf("event = %+v", got)
	}
	waitUntil(t, "a journal line", func() bool {
		for _, line := range log.snapshot() {
			if strings.Contains(line, `"cpu"`) && strings.Contains(line, "source unreadable") {
				return true
			}
		}
		return false
	})
}

// TestMain_StartsTheRuntimeOnlyThroughStartCollectors pins the wiring in
// main itself: a test of startCollectors alone would stay green if main went
// back to calling rt.Start on a runtime without Events.
func TestMain_StartsTheRuntimeOnlyThroughStartCollectors(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "main.go", nil, 0)
	if err != nil {
		t.Fatalf("parsing main.go: %v", err)
	}
	var mainFn *ast.FuncDecl
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Name.Name == "main" && fn.Recv == nil {
			mainFn = fn
		}
	}
	if mainFn == nil {
		t.Fatal("func main not found in main.go")
	}

	var callsStartCollectors bool
	ast.Inspect(mainFn.Body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch fun := call.Fun.(type) {
		case *ast.Ident:
			if fun.Name == "startCollectors" {
				callsStartCollectors = true
			}
		case *ast.SelectorExpr:
			if fun.Sel.Name == "Start" {
				if x, ok := fun.X.(*ast.Ident); ok && x.Name == "rt" {
					t.Errorf("main calls rt.Start directly at %s; start the runtime through startCollectors so Events is wired", fset.Position(call.Pos()))
				}
			}
		}
		return true
	})
	if !callsStartCollectors {
		t.Fatal("main does not call startCollectors: Runtime.Events would stay nil")
	}
}

// tickClock is an injected collector.Clock whose tickers fire only when the
// test says so.
type tickClock struct {
	mu      sync.Mutex
	tickers []chan time.Time
}

type tickClockTicker struct{ ch chan time.Time }

func (t tickClockTicker) C() <-chan time.Time { return t.ch }
func (tickClockTicker) Stop()                 {}

func (c *tickClock) Now() time.Time { return time.Now() }

func (c *tickClock) NewTicker(time.Duration) collector.Ticker {
	ch := make(chan time.Time, 1)
	c.mu.Lock()
	c.tickers = append(c.tickers, ch)
	c.mu.Unlock()
	return tickClockTicker{ch: ch}
}

func (c *tickClock) tick() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ch := range c.tickers {
		select {
		case ch <- time.Now():
		default:
		}
	}
}

// writeLoadedHostProc lays out a /proc and /sys for a 32-core host with 16
// physical disks. cycle moves the CPU counters forward so every cycle after
// the first has a delta to emit, as on a real host.
func writeLoadedHostProc(t *testing.T, root string, cycle int) {
	t.Helper()
	var stat strings.Builder
	busy := 1000 + cycle*500
	fmt.Fprintf(&stat, "cpu  %d 0 %d %d 0 0 0 0 0 0\n", busy*32, busy*32, 100000*32+cycle*100)
	for i := 0; i < 32; i++ {
		fmt.Fprintf(&stat, "cpu%d %d 0 %d %d 0 0 0 0 0 0\n", i, busy, busy, 100000+cycle*100)
	}
	stat.WriteString("intr 0\nctxt 0\nbtime 1700000000\nprocesses 1\nprocs_running 40\nprocs_blocked 12\n")
	mustWrite(t, filepath.Join(root, "proc", "stat"), stat.String())

	var diskstats strings.Builder
	for i := 0; i < 16; i++ {
		name := fmt.Sprintf("sd%c", 'a'+i)
		fmt.Fprintf(&diskstats, "8 %d %s 100 0 %d 0 100 0 %d 0 0 0 0\n", i*16, name, 2048+cycle, 4096+cycle)
		mustWrite(t, filepath.Join(root, "sys", "block", name, "device", "model"), "fixture\n")
	}
	mustWrite(t, filepath.Join(root, "proc", "diskstats"), diskstats.String())

	mustWrite(t, filepath.Join(root, "proc", "meminfo"), "MemTotal:       65536000 kB\nMemFree:         1024000 kB\nMemAvailable:    2048000 kB\nBuffers:          102400 kB\nCached:          4096000 kB\nSwapCached:            0 kB\nShmem:            204800 kB\nSReclaimable:     409600 kB\nSwapTotal:       8192000 kB\nSwapFree:        8000000 kB\n")
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestLoadedHost_SlowSinkDisablesCPUAndDiskIOButNotMemory reproduces the
// production incident at a reduced time scale. The real collectors read
// tiny procfs files; what scales with the host is the number of samples
// they emit per cycle, and the agent's WAL fsyncs every sample under one
// mutex (agentbuffer.Buffer.Append → segmentWriter.write). When each fsync
// takes milliseconds on a saturated disk, cpu (one gauge per core + total)
// and diskio (two counters per disk) blow through the hard timeout every
// cycle and are disabled at the third, while memory (eight gauges) and
// network (two per device-backed interface) stay under it.
//
// Scale: 4 ms per emission against an 80 ms timeout stands for ~150 ms per
// fsync against the production 5 s (cpu.Register: 10 s interval, 5 s
// configured timeout; effectiveTimeout = min(8 s, 5 s)).
func TestLoadedHost_SlowSinkDisablesCPUAndDiskIOButNotMemory(t *testing.T) {
	root := t.TempDir()
	writeLoadedHostProc(t, root, 0)

	cfg := collector.Config{
		"procfs_path": filepath.Join(root, "proc"),
		"proc_root":   filepath.Join(root, "proc"),
		"sys_root":    filepath.Join(root, "sys"),
	}
	host := &collector.HostInfo{ID: "host-quarry-01", Hostname: "quarry-01"}
	var regs []collector.Registration
	for _, c := range []collector.Collector{cpu.New(), diskio.New(), memory.New()} {
		if err := c.Init(context.Background(), cfg, host); err != nil {
			t.Fatalf("init %s: %v", c.Name(), err)
		}
		regs = append(regs, collector.Registration{Collector: c, Interval: 100 * time.Millisecond, Timeout: 80 * time.Millisecond})
	}

	sink := &concurrentSink{perEmission: 4 * time.Millisecond}
	log := &lockedLog{}
	clock := &tickClock{}
	rt := collector.Runtime{Clock: clock}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startCollectors(ctx, &rt, regs, sink, host.ID, log.Printf)
	defer rt.Close()

	// The first cycle only sets cpu's baseline; the next three each time out.
	for cycle := 1; cycle <= 4; cycle++ {
		clock.tick()
		// Let every Collect, including the ones the runtime abandoned at the
		// deadline, finish before the counters move again: an abandoned
		// Collect keeps running and would otherwise race the next one.
		time.Sleep(250 * time.Millisecond)
		writeLoadedHostProc(t, root, cycle)
	}

	disabled := map[string]collector.Event{}
	for _, e := range sink.eventsOfType(collector.DisabledEventType) {
		disabled[e.Attrs["collector"]] = e
	}
	for _, name := range []string{"cpu", "diskio"} {
		e, ok := disabled[name]
		if !ok {
			t.Errorf("%s was not disabled; journal: %q", name, log.snapshot())
			continue
		}
		if e.Attrs["stage"] != collector.DisabledStageRuntime {
			t.Errorf("%s disable stage = %q, want runtime", name, e.Attrs["stage"])
		}
	}
	if _, ok := disabled["memory"]; ok {
		t.Errorf("memory was disabled too; it emits 8 samples and should stay under the timeout")
	}
}
