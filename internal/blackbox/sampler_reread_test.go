package blackbox

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/procfs"
)

// The sampler used to parse /proc/stat with procfs; parseProcStat must give
// the same per-CPU values, in the same unit, so CPUBusyPct is unchanged.
func TestParseProcStat_MatchesProcfs(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	var b strings.Builder
	b.WriteString("cpu  9 9 9 9 9 9 9 9 0 0\n")
	for cpu := range 40 {
		if cpu == 7 {
			continue // a gap, like an offline CPU
		}
		fmt.Fprintf(&b, "cpu%d", cpu)
		for range 10 {
			fmt.Fprintf(&b, " %d", rng.Uint64N(1<<40))
		}
		b.WriteByte('\n')
	}
	b.WriteString("intr 12345 1 2 3\nctxt 999\nbtime 1700000000\nprocesses 4242\nprocs_running 7\nprocs_blocked 2\nsoftirq 1 2 3 4 5 6 7 8 9 10 11\n")
	root := t.TempDir()
	writeFixture(t, filepath.Join(root, "stat"), b.String())

	fs, err := procfs.NewFS(root)
	if err != nil {
		t.Fatal(err)
	}
	want, err := fs.Stat()
	if err != nil {
		t.Fatal(err)
	}
	got := map[int64]cpuStat{}
	running, blocked, ok := parseProcStat([]byte(b.String()), got)
	if !ok || running != uint32(want.ProcessesRunning) || blocked != uint32(want.ProcessesBlocked) {
		t.Fatalf("parseProcStat = running %d, blocked %d, ok %v; procfs says %d, %d", running, blocked, ok, want.ProcessesRunning, want.ProcessesBlocked)
	}
	if len(got) != len(want.CPU) {
		t.Fatalf("parsed %d CPUs, procfs %d", len(got), len(want.CPU))
	}
	for id, w := range want.CPU {
		g, ok := got[id]
		if !ok {
			t.Fatalf("cpu%d missing", id)
		}
		wantStat := cpuStat{User: w.User, Nice: w.Nice, System: w.System, Idle: w.Idle, Iowait: w.Iowait, IRQ: w.IRQ, SoftIRQ: w.SoftIRQ, Steal: w.Steal}
		if g != wantStat {
			t.Fatalf("cpu%d = %+v, procfs %+v", id, g, wantStat)
		}
	}
}

func TestParseProcStat_ShortAndMalformedLines(t *testing.T) {
	got := map[int64]cpuStat{}
	_, _, ok := parseProcStat([]byte("cpu 1 2 3 4\ncpu0 100 0 0 300\ncpuX 1 2 3 4\ncpu1 5 x\n"), got)
	if !ok {
		t.Fatal("ok = false with CPU lines present")
	}
	want := map[int64]cpuStat{0: {User: 1, Idle: 3}, 1: {User: 0.05}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if _, _, ok := parseProcStat([]byte("intr 1\n"), map[int64]cpuStat{}); ok {
		t.Fatal("ok = true without any CPU line")
	}
}

func TestInterruptTotalsPreserveColumnSemantics(t *testing.T) {
	cases := []struct {
		name string
		data string
		cpus int
		want []uint64
		ok   bool
	}{
		{name: "missing header", cpus: 2},
		{name: "non-numeric columns", data: "CPU0 CPU1\n0: 10 20 timer\nERR: 2 bad trailing\n", cpus: 2, want: []uint64{12, 20}, ok: true},
		{name: "limited columns", data: "CPU0 CPU1\n0: 10 20 timer\n", cpus: 1, want: []uint64{10}, ok: true},
		{name: "short line and blank line", data: "CPU0 CPU1\nNMI: 4\n\n0: 1 1 x\n", cpus: 2, want: []uint64{5, 1}, ok: true},
		{name: "no trailing newline", data: "CPU0 CPU1\n0: 1 2", cpus: 2, want: []uint64{1, 2}, ok: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := parseInterruptTotals([]byte(tc.data), tc.cpus, nil)
			if ok != tc.ok || !slices.Equal(got, tc.want) {
				t.Fatalf("got %v, %v; want %v, %v", got, ok, tc.want, tc.ok)
			}
		})
	}
}

// The buffer passed in is reused and fully reset: a second parse into it
// must not carry sums over from the first.
func TestInterruptTotalsReuseBuffer(t *testing.T) {
	first, _ := parseInterruptTotals([]byte("CPU0 CPU1\n0: 10 20\n"), 2, nil)
	second, _ := parseInterruptTotals([]byte("CPU0 CPU1\n0: 1 2\n"), 2, first)
	if !slices.Equal(second, []uint64{1, 2}) || &second[0] != &first[0] {
		t.Fatalf("second parse = %v (reused: %v), want [1 2] in the same buffer", second, &second[0] == &first[0])
	}
}

// A steady sample must not allocate per IRQ line, per CPU or per sensor: the
// black box runs every second for the life of the agent, and its garbage is
// collected by the same process that ADR-0024 budgets.
func TestSampler_SteadySampleAllocationsDoNotScale(t *testing.T) {
	allocs := func(cpus, irqs, sensors int) float64 {
		t.Helper()
		procRoot, sysRoot := newFixtureRoots(t)
		var stat, intr strings.Builder
		stat.WriteString(fmtLine("cpu", 1, 1))
		intr.WriteString("     ")
		for cpu := range cpus {
			stat.WriteString(fmtLine(fmt.Sprintf("cpu%d", cpu), 1, 1))
			fmt.Fprintf(&intr, " CPU%d", cpu)
			base := filepath.Join(sysRoot, "devices", "system", "cpu", fmt.Sprintf("cpu%d", cpu))
			writeFixture(t, filepath.Join(base, "cpufreq", "scaling_cur_freq"), "3200000\n")
			writeFixture(t, filepath.Join(base, "thermal_throttle", "core_throttle_count"), "0\n")
		}
		stat.WriteString("procs_running 1\nprocs_blocked 0\n")
		intr.WriteString("\n")
		for irq := range irqs {
			fmt.Fprintf(&intr, "%d:%s IO-APIC edge timer\n", irq, strings.Repeat(" 7", cpus))
		}
		for n := range sensors {
			writeFixture(t, filepath.Join(sysRoot, "class", "hwmon", "hwmon2", fmt.Sprintf("temp%d_input", n+1)), "40000\n")
		}
		writeFixture(t, filepath.Join(procRoot, "stat"), stat.String())
		writeFixture(t, filepath.Join(procRoot, "interrupts"), intr.String())
		s, err := NewSampler(procRoot, sysRoot)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.Close)
		now := time.Unix(1000, 0)
		for range 3 {
			now = now.Add(time.Second)
			s.Sample(now)
		}
		return testing.AllocsPerRun(20, func() {
			now = now.Add(time.Second)
			s.Sample(now)
		})
	}
	small := allocs(2, 2, 1)
	large := allocs(48, 300, 20)
	// Under -race, sync.Pool drops a random share of Put calls, so the same
	// fixed-cost sample can count one or two allocations more or less from run
	// to run. Allocating per CPU, per IRQ line or per sensor would add at least
	// 46 on the large host, so a slack of a few allocations cannot hide it.
	const raceNoise = 4
	if large > small+raceNoise {
		t.Fatalf("allocations per steady sample grow with the host: 2 CPUs/2 IRQs/1 sensor %.0f, 48 CPUs/300 IRQs/20 sensors %.0f", small, large)
	}
	t.Logf("allocations per steady sample: %.0f (small host), %.0f (large host)", small, large)
}

// The hwmon layout is kept between samples but follows the devices: a
// device that appears is read on the next sample, one that disappears is
// dropped, and an input that stops being readable is skipped, exactly as
// when every directory was listed every second.
func TestSampler_SensorsFollowHwmonDevices(t *testing.T) {
	procRoot, sysRoot := newFixtureRoots(t)
	hwmonRoot := filepath.Join(sysRoot, "class", "hwmon")
	s, err := NewSampler(procRoot, sysRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	now := time.Unix(1000, 0)
	sensors := func() []int32 {
		t.Helper()
		now = now.Add(time.Second)
		sample := s.Sample(now)
		return slices.Clone(sample.SensorTempMilliC[:sample.NumSensors])
	}

	if got := sensors(); !slices.Equal(got, []int32{45000, 62000}) {
		t.Fatalf("initial sensors = %v", got)
	}
	writeFixture(t, filepath.Join(hwmonRoot, "hwmon1", "temp1_input"), "63000\n")
	if got := sensors(); !slices.Equal(got, []int32{45000, 63000}) {
		t.Fatalf("after a value change = %v, want the new value read in place", got)
	}
	writeFixture(t, filepath.Join(hwmonRoot, "hwmon0b", "temp1_input"), "50000\n")
	if got := sensors(); !slices.Equal(got, []int32{45000, 50000, 63000}) {
		t.Fatalf("after a device appeared = %v, want it in directory order", got)
	}
	writeFixture(t, filepath.Join(hwmonRoot, "hwmon0b", "temp1_input"), "not a number\n")
	if got := sensors(); !slices.Equal(got, []int32{45000, 63000}) {
		t.Fatalf("with an unreadable input = %v, want it skipped", got)
	}
	if err := os.RemoveAll(filepath.Join(hwmonRoot, "hwmon0b")); err != nil {
		t.Fatal(err)
	}
	if got := sensors(); !slices.Equal(got, []int32{45000, 63000}) {
		t.Fatalf("after a device disappeared = %v", got)
	}
}

// An input added to a device that is already known is picked up by the
// periodic walk, within sensorRewalkEvery samples.
func TestSampler_SensorsRewalkPeriodically(t *testing.T) {
	procRoot, sysRoot := newFixtureRoots(t)
	s, err := NewSampler(procRoot, sysRoot)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	now := time.Unix(1000, 0)
	s.Sample(now)
	writeFixture(t, filepath.Join(sysRoot, "class", "hwmon", "hwmon1", "temp2_input"), "70000\n")
	for i := 1; i <= sensorRewalkEvery; i++ {
		now = now.Add(time.Second)
		if sample := s.Sample(now); sample.NumSensors == 3 {
			return
		}
	}
	t.Fatalf("a new input in a known device was not seen within %d samples", sensorRewalkEvery)
}

// A file that grows past the read buffer is read again from the start with
// a larger buffer, never stitched from two reads.
func TestFileCache_GrowsBufferForLargeFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big")
	content := strings.Repeat("0123456789abcdef", 3*initialReadBuffer/16+5)
	writeFixture(t, path, "small\n")
	c := newFileCache()
	defer c.close()
	if got, err := c.read(path); err != nil || string(got) != "small\n" {
		t.Fatalf("first read = %q, %v", got, err)
	}
	writeFixture(t, path, content)
	if got, err := c.read(path); err != nil || string(got) != content {
		t.Fatalf("read after growth: %d bytes, %v; want %d bytes", len(got), err, len(content))
	}
	if len(c.files) != 1 {
		t.Fatalf("cache holds %d descriptors, want 1", len(c.files))
	}
}

// A path that cannot be opened is not cached, and is retried on the next read.
func TestFileCache_MissingFileIsRetried(t *testing.T) {
	path := filepath.Join(t.TempDir(), "later")
	c := newFileCache()
	defer c.close()
	if _, err := c.read(path); err == nil {
		t.Fatal("read of a missing file succeeded")
	}
	writeFixture(t, path, "42\n")
	if got, err := c.read(path); err != nil || string(got) != "42\n" {
		t.Fatalf("read after the file appeared = %q, %v", got, err)
	}
}
