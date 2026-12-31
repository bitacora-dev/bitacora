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
// it against the ADR-0001 ceiling (≤60 MB RSS, ≤2% of one core) over one
// steady-state collection cycle.
//
// It is deliberately not parallel, and neither is
// TestResourceBudget_DetectsSustainedCPU: the agents that test starts would
// otherwise run beside this one and compete with it for the same cores,
// system bus and Docker daemon.
func TestResourceBudget(t *testing.T) {
	m, ok := measureAgentSteadyState(t, buildAgent(t, nil))
	if !ok {
		return
	}
	t.Logf("agent with blackbox: %s", m)
	if err := m.checkBudget(); err != nil {
		t.Fatalf("agent exceeded ADR-0001 resource budget: %v\n%s", err, m)
	}
}

// TestResourceBudget_DetectsSustainedCPU proves the measurement above cannot
// hide a real regression. It builds the agent with a test-only file (added
// through `go build -overlay`, so product code is untouched) that burns a
// fixed fraction of one core for the whole life of the process, and measures
// it exactly like TestResourceBudget does. An agent burning 3 % of a core on
// top of its own work must fail the budget; one burning 0.5 % on top of its
// own work must pass.
func TestResourceBudget_DetectsSustainedCPU(t *testing.T) {
	cases := []struct {
		name       string
		injected   float64
		wantBreach bool
	}{
		{name: "injected 3% of a core fails", injected: 0.03, wantBreach: true},
		{name: "injected 0.5% of a core passes", injected: 0.005, wantBreach: false},
	}
	var wg sync.WaitGroup
	results := make([]steadyStateMeasurement, len(cases))
	complete := make([]bool, len(cases))
	for i, tc := range cases {
		bin := buildAgent(t, map[string]string{"zz_injected_cpu_budget_hook.go": injectedCPUHook(tc.injected)})
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], complete[i] = measureAgentSteadyState(t, bin)
		}()
	}
	wg.Wait()
	for i := range cases {
		if !complete[i] {
			return
		}
	}

	for i, tc := range cases {
		m := results[i]
		err := m.checkBudget()
		t.Logf("%s: %s", tc.name, m)
		if tc.wantBreach {
			if err == nil || !strings.Contains(err.Error(), "CPU fraction") {
				t.Errorf("%s: budget check = %v, want a CPU fraction breach\n%s", tc.name, err, m)
			}
			// The injected burn alone is 3 % of the window; the meter must see
			// at least that (minus one 10 ms clock tick over 30 s).
			if got := m.cpuFraction(); got < tc.injected-0.001 {
				t.Errorf("%s: measured %.4f, want at least the injected %.4f\n%s", tc.name, got, tc.injected, m)
			}
		} else if err != nil {
			t.Errorf("%s: budget check = %v, want within budget\n%s", tc.name, err, m)
		}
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

// String prints the estimator and every sample it was computed from.
func (m steadyStateMeasurement) String() string {
	var b strings.Builder
	first, last := m.samples[0], m.samples[len(m.samples)-1]
	fmt.Fprintf(&b, "cpu_fraction=%.6f over %s (from +%s to +%s after launch) max_rss_bytes=%d",
		m.cpuFraction(), last.at.Sub(first.at).Round(time.Millisecond),
		first.at.Sub(m.launched).Round(time.Millisecond), last.at.Sub(m.launched).Round(time.Millisecond), m.maxRSS())
	for i := 1; i < len(m.samples); i++ {
		prev, cur := m.samples[i-1], m.samples[i]
		fmt.Fprintf(&b, "\n  sub-window %d: +%s..+%s cpu_seconds=%.2f cpu_fraction=%.6f rss_bytes=%d",
			i, prev.at.Sub(m.launched).Round(time.Millisecond), cur.at.Sub(m.launched).Round(time.Millisecond),
			cur.cpuSeconds-prev.cpuSeconds, (cur.cpuSeconds-prev.cpuSeconds)/cur.at.Sub(prev.at).Seconds(), cur.rssBytes)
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
			if injectedThreadCPU()-base < target {
				for spin := time.Now(); time.Since(spin) < 200*time.Microsecond; {
				}
				continue
			}
			time.Sleep(50 * time.Millisecond)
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
