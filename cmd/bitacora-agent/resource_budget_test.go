//go:build linux

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/resourcebudget"
)

// How the steady-state CPU of the agent is measured.
//
// The agent's CPU is periodic, not flat. collector.Runtime starts one ticker
// per collector when the agent starts and collects at start + k×interval;
// buildRegistry uses 5 s, 10 s, 15 s and 30 s cadences for everything that
// runs more often than once a minute. A window shorter than 30 s therefore
// measures a phase-dependent subset of the cycle, and the first Collect of a
// collector is a cold one (D-Bus connection, Docker client, first /proc and
// /sys walk): the first 30 s tick costs several times what the later ones do.
//
// So the budget is applied to ADR-0024's rate, (cpu_end − cpu_start) /
// (t_end − t_start), over one whole 30 s cycle that starts after that first
// cycle. The window edges sit 2.5 s away from the 5 s tick grid, so every
// collector with a cadence of 30 s or less fires exactly 30 s / interval
// times inside the window whatever the start-up delay. The window is split
// into three 10 s sub-windows that are reported, never used as the estimator:
// a median or a minimum of them would drop the sub-window holding the 30 s
// collectors' tick and hide a regression confined to those collectors, while
// the mean over the whole window is exactly the steady-state rate.
const (
	// budgetWarmup ends 2.5 s after the first tick of the 30 s collectors.
	budgetWarmup = 32500 * time.Millisecond
	// budgetSubWindow × budgetSubWindows is one full 30 s collection cycle.
	budgetSubWindow  = 10 * time.Second
	budgetSubWindows = 3
)

// TestResourceBudget builds and launches the real agent binary and checks
// it against ADR-0024's ceiling (≤ 60 MiB RSS, ≤ 2 % of one core) over one
// steady-state collection cycle.
//
// In the same window it launches two more builds of the agent with a
// test-only file added (through `go build -overlay`, so product code is
// untouched) that burns a fixed fraction of one core for the whole life of
// the process, and measures them exactly the same way. That proves the
// measurement cannot hide a real regression: an agent burning 3 % of a core
// on top of its own work must breach the budget, one burning 0.5 % must not.
//
// The three agents run at the same time so the whole test takes one warm-up
// and one cycle instead of three. Their own work is a few percent of one
// core together, and the CPU of other processes is never charged to an agent:
// each one is metered from its own /proc/<pid>/stat.
func TestResourceBudget(t *testing.T) {
	agents := []struct {
		name       string
		injected   float64
		wantBreach bool
	}{
		{name: "agent within budget"},
		{name: "injected 3% of a core fails", injected: 0.03, wantBreach: true},
		{name: "injected 0.5% of a core passes", injected: 0.005},
	}
	bins := make([]string, len(agents))
	for i, a := range agents {
		var overlay map[string]string
		if a.injected > 0 {
			overlay = map[string]string{"zz_injected_cpu_budget_hook.go": injectedCPUHook(a.injected)}
		}
		bins[i] = buildAgent(t, overlay)
	}

	var wg sync.WaitGroup
	results := make([]steadyStateMeasurement, len(agents))
	complete := make([]bool, len(agents))
	for i := range agents {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], complete[i] = measureAgentSteadyState(t, bins[i])
		}()
	}
	wg.Wait()
	for i := range agents {
		if !complete[i] {
			return // measureAgentSteadyState already failed the test
		}
	}

	for i, a := range agents {
		m := results[i]
		t.Run(a.name, func(t *testing.T) {
			t.Logf("%s", m)
			err := m.checkBudget()
			switch {
			case a.injected == 0:
				if err != nil {
					t.Fatalf("agent exceeded the ADR-0024 resource budget: %v\n%s", err, m)
				}
			case a.wantBreach:
				if err == nil || !strings.Contains(err.Error(), "CPU fraction") {
					t.Errorf("budget check = %v, want a CPU fraction breach\n%s", err, m)
				}
				// The injected burn alone is a.injected of the window; the
				// meter must see at least that (minus one 10 ms clock tick
				// over 30 s).
				if got := m.cpuFraction(); got < a.injected-0.001 {
					t.Errorf("measured %.4f, want at least the injected %.4f\n%s", got, a.injected, m)
				}
			default:
				if err != nil {
					t.Errorf("budget check = %v, want within budget\n%s", err, m)
				}
			}
		})
	}
}

// resourceSample is one /proc reading of the agent process.
type resourceSample struct {
	at         time.Time
	rssBytes   uint64
	cpuSeconds float64
}

// steadyStateMeasurement is the baseline sample taken after budgetWarmup
// followed by one sample per sub-window.
type steadyStateMeasurement struct {
	launched time.Time
	samples  []resourceSample
}

// cpuFraction is ADR-0024's rate over the whole steady-state window.
func (m steadyStateMeasurement) cpuFraction() float64 {
	first, last := m.samples[0], m.samples[len(m.samples)-1]
	return (last.cpuSeconds - first.cpuSeconds) / last.at.Sub(first.at).Seconds()
}

// maxRSS is the largest RSS seen at any sample: the limit holds throughout.
func (m steadyStateMeasurement) maxRSS() uint64 {
	var peak uint64
	for _, s := range m.samples {
		peak = max(peak, s.rssBytes)
	}
	return peak
}

func (m steadyStateMeasurement) checkBudget() error {
	return resourcebudget.CheckBudget(m.maxRSS(), m.cpuFraction())
}

// String prints the estimator, every raw sample it was computed from and
// the rate of each sub-window.
func (m steadyStateMeasurement) String() string {
	var b strings.Builder
	first, last := m.samples[0], m.samples[len(m.samples)-1]
	fmt.Fprintf(&b, "cpu_fraction=%.6f over %s (from +%s to +%s after launch) max_rss_bytes=%d",
		m.cpuFraction(), last.at.Sub(first.at).Round(time.Millisecond),
		first.at.Sub(m.launched).Round(time.Millisecond), last.at.Sub(m.launched).Round(time.Millisecond), m.maxRSS())
	for i, s := range m.samples {
		fmt.Fprintf(&b, "\n  sample %d: +%s cpu_seconds=%.2f rss_bytes=%d", i, s.at.Sub(m.launched).Round(time.Millisecond), s.cpuSeconds, s.rssBytes)
	}
	for i := 1; i < len(m.samples); i++ {
		prev, cur := m.samples[i-1], m.samples[i]
		fmt.Fprintf(&b, "\n  sub-window %d: +%s..+%s cpu_seconds=%.2f cpu_fraction=%.6f",
			i, prev.at.Sub(m.launched).Round(time.Millisecond), cur.at.Sub(m.launched).Round(time.Millisecond),
			cur.cpuSeconds-prev.cpuSeconds, (cur.cpuSeconds-prev.cpuSeconds)/cur.at.Sub(prev.at).Seconds())
	}
	return b.String()
}

// measureAgentSteadyState launches bin with temporary state paths, waits out
// budgetWarmup and samples the process at the start of the steady-state
// window and at the end of each sub-window. It fails the test if the agent
// exits before any sample: a process that is gone cannot be compliant, and
// ok is false so the caller never checks an incomplete measurement.
// Deadlines are absolute from the baseline, so a late wake-up on a busy host
// widens the measured wall time instead of shifting later windows.
func measureAgentSteadyState(t *testing.T, bin string) (m steadyStateMeasurement, ok bool) {
	t.Helper()
	state := t.TempDir()
	cmd := exec.Command(bin,
		"-host-id-path", filepath.Join(state, "host_id"),
		"-spool-dir", filepath.Join(state, "spool"),
		"-blackbox-path", filepath.Join(state, "blackbox.dat"),
		"-systemd-cursor-file", filepath.Join(state, "systemd-jobs.json"),
	)
	if err := cmd.Start(); err != nil {
		t.Errorf("failed to start agent: %v", err)
		return m, false
	}
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	m.launched = time.Now()
	sample := func(deadline time.Time) bool {
		time.Sleep(time.Until(deadline))
		rss, cpu, err := resourcebudget.Sample(cmd.Process.Pid)
		at := time.Now()
		if err != nil {
			t.Errorf("agent exited before resource sample %d (+%s after launch): %v", len(m.samples), at.Sub(m.launched).Round(time.Millisecond), err)
			return false
		}
		m.samples = append(m.samples, resourceSample{at: at, rssBytes: rss, cpuSeconds: cpu})
		return true
	}
	if !sample(m.launched.Add(budgetWarmup)) {
		return m, false
	}
	baseline := m.samples[0].at
	for i := 1; i <= budgetSubWindows; i++ {
		if !sample(baseline.Add(time.Duration(i) * budgetSubWindow)) {
			return m, false
		}
	}
	return m, true
}

// buildAgent builds this package's agent binary. overlay adds test-only
// files to the package through `go build -overlay`; the files never touch
// the source tree.
func buildAgent(t *testing.T, overlay map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bitacora-agent")
	args := []string{"build", "-o", bin}
	if len(overlay) > 0 {
		pkgDir, err := os.Getwd()
		if err != nil {
			t.Fatal(err)
		}
		replace := map[string]string{}
		for name, src := range overlay {
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
			replace[filepath.Join(pkgDir, name)] = path
		}
		raw, err := json.Marshal(map[string]any{"Replace": replace})
		if err != nil {
			t.Fatal(err)
		}
		overlayPath := filepath.Join(dir, "overlay.json")
		if err := os.WriteFile(overlayPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-overlay", overlayPath)
	}
	cmd := exec.Command("go", append(args, ".")...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building agent: %v\n%s", err, out)
	}
	return bin
}

// injectedCPUHook is the source of a test-only file for package main that
// makes the agent burn fraction of one core for its whole life. It meters
// its own thread's CPU time (RUSAGE_THREAD) instead of wall time, so on a
// saturated host it catches up after being descheduled and the burn stays
// at fraction instead of shrinking with the CPU share it gets.
//
// The hook must cost nothing beyond the burn it is asked for, or the 0.5 %
// case would really test more: it wakes once a second, burns what it owes
// in one go and checks its thread CPU every 200 µs while spinning. An
// earlier version woke every 50 ms and added about 0.4 % of a core of its
// own on top of the requested burn. The burn lags by at most one second's
// worth, fraction / 30 of the 30 s window.
func injectedCPUHook(fraction float64) string {
	return fmt.Sprintf(`package main

import (
	"runtime"
	"syscall"
	"time"
)

const injectedCPUFraction = %g

func init() {
	go func() {
		runtime.LockOSThread()
		start, base := time.Now(), injectedThreadCPU()
		for {
			target := time.Duration(injectedCPUFraction * float64(time.Since(start)))
			for injectedThreadCPU()-base < target {
				for spin := time.Now(); time.Since(spin) < 200*time.Microsecond; {
				}
			}
			time.Sleep(time.Second)
		}
	}()
}

func injectedThreadCPU() time.Duration {
	var ru syscall.Rusage
	const rusageThread = 1 // RUSAGE_THREAD
	if err := syscall.Getrusage(rusageThread, &ru); err != nil {
		panic(err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}
`, fraction)
}
