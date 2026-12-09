//go:build linux && loadharness

package main

// The load harness behind the ADR-0024 investigation. It is not part of CI
// (build tag loadharness): it runs the real agent binary for minutes against
// the real /proc, /sys, system bus, journal and Docker of the machine that
// runs it, so its numbers are only meaningful on a host that resembles the
// one being investigated. What it adds on top of the host:
//
//   - a hub: the real transport.Server over h2c on loopback, accepting every
//     batch (BITACORA_LOAD_HUB=up), or a closed loopback port so the outbound
//     buffer only grows (BITACORA_LOAD_HUB=down);
//   - a read-only Docker metadata proxy to /var/run/docker.sock, standing in
//     for docker-socket-proxy (GET only);
//   - a journald cursor seeded at the current end of the journal, so the
//     collector follows new lines from a saved position (see
//     seedJournaldCursor for why it is not left empty);
//   - a steady journal producer (systemd-cat) at BITACORA_LOAD_JOURNAL_RATE
//     lines per second, visible to the agent's user through its per-UID
//     journal file.
//
// It records VmRSS and CPU time every 10 s, enables the agent's -profile-dir
// hook and stops the agent with SIGTERM so the heap profile and the memory
// report describe the steady state. Run it, for example, with:
//
//	BITACORA_LOAD_OUT=/tmp/load-up BITACORA_LOAD_DURATION=10m \
//	  go test -tags loadharness -run TestLoadHarness -timeout 0 -v ./cmd/bitacora-agent
//
// BITACORA_LOAD_BIN runs a prebuilt binary instead of building this tree, so
// the same harness can compare two commits.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/resourcebudget"
	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

const loadToken = "load-harness-token"

type loadTokens struct{ hostID atomic.Value }

func (l *loadTokens) Lookup(_ context.Context, token string) (string, bool, error) {
	if token != loadToken {
		return "", false, nil
	}
	// The harness does not know the host ID before the agent creates it, so
	// it binds the token to whatever host the first batch claims.
	id, _ := l.hostID.Load().(string)
	return id, id != "", nil
}

type countingReceiver struct{ batches atomic.Int64 }

func (c *countingReceiver) ReceiveBatch(_ context.Context, _ string, b *bitacorapb.Batch) error {
	c.batches.Add(1)
	return nil
}

type loadSample struct {
	at  time.Duration
	rss uint64
	cpu float64
}

func TestLoadHarness(t *testing.T) {
	out := os.Getenv("BITACORA_LOAD_OUT")
	if out == "" {
		t.Skip("set BITACORA_LOAD_OUT to an empty directory to run the load harness")
	}
	if err := os.MkdirAll(out, 0o700); err != nil {
		t.Fatal(err)
	}
	duration := envDuration(t, "BITACORA_LOAD_DURATION", 5*time.Minute)
	rate := envInt(t, "BITACORA_LOAD_JOURNAL_RATE", 20)
	hubMode := os.Getenv("BITACORA_LOAD_HUB")
	if hubMode == "" {
		hubMode = "up"
	}

	bin := os.Getenv("BITACORA_LOAD_BIN")
	if bin == "" {
		bin = buildAgent(t)
	}
	state := filepath.Join(out, "state")
	profiles := filepath.Join(out, "profiles")
	for _, dir := range []string{state, profiles} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	hostIDPath := filepath.Join(state, "host_id")

	journaldCursor := filepath.Join(state, "journald.cursor")
	seedJournaldCursor(t, journaldCursor)

	hubURL, receiver := startLoadHub(t, hubMode, hostIDPath)
	dockerURL := startDockerProxy(t)
	stopJournal := startJournalProducer(t, rate)
	defer stopJournal()

	cmd := exec.Command(bin,
		"-hub-url", hubURL,
		"-host-id-path", hostIDPath,
		"-spool-dir", filepath.Join(state, "spool"),
		"-blackbox-path", filepath.Join(state, "blackbox.dat"),
		"-systemd-cursor-file", filepath.Join(state, "systemd-jobs.json"),
		"-journald-cursor-file", journaldCursor,
		"-docker-socket-proxy-url", dockerURL,
		"-scheduled-jobs-file", filepath.Join(state, "scheduled-jobs.yaml"),
		"-job-spool-dir", filepath.Join(state, "jobs"),
		"-profile-dir", profiles,
	)
	cmd.Env = append(os.Environ(), "BITACORA_TOKEN="+loadToken)
	logFile, err := os.Create(filepath.Join(out, "agent.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	cmd.Stdout, cmd.Stderr = logFile, logFile
	started := time.Now()
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting agent: %v", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	var samples []loadSample
	ticker := time.NewTicker(10 * time.Second)
	deadline := time.After(duration)
sampling:
	for {
		rss, cpu, err := resourcebudget.Sample(cmd.Process.Pid)
		if err != nil {
			t.Fatalf("agent exited during the run: %v (see %s)", err, logFile.Name())
		}
		samples = append(samples, loadSample{at: time.Since(started), rss: rss, cpu: cpu})
		select {
		case <-ticker.C:
		case <-deadline:
			break sampling
		case err := <-exited:
			t.Fatalf("agent exited during the run: %v (see %s)", err, logFile.Name())
		}
	}
	ticker.Stop()
	_ = cmd.Process.Signal(syscall.SIGTERM)
	select {
	case <-exited:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("agent did not stop within 30s of SIGTERM")
	}

	summary := summarise(samples, hubMode, rate, receiver)
	summary += spoolSize(filepath.Join(state, "spool"))
	if err := os.WriteFile(filepath.Join(out, "summary.txt"), []byte(summary), 0o600); err != nil {
		t.Fatal(err)
	}
	writeSamples(t, filepath.Join(out, "samples.tsv"), samples)
	t.Logf("\n%s\nprofiles in %s", summary, profiles)
}

// summarise reports the whole run and its steady state, defined as every
// sample after the first minute. The budget itself has no warm-up window
// (ADR-0024); the split only keeps start-up cost from being mistaken for a
// per-cycle cost when comparing two builds.
func summarise(samples []loadSample, hubMode string, rate int, receiver *countingReceiver) string {
	last := samples[len(samples)-1]
	steady := samples
	for i, s := range samples {
		if s.at >= time.Minute {
			steady = samples[i:]
			break
		}
	}
	rss := make([]uint64, 0, len(steady))
	var peak uint64
	for _, s := range steady {
		rss = append(rss, s.rss)
	}
	for _, s := range samples {
		peak = max(peak, s.rss)
	}
	sort.Slice(rss, func(i, j int) bool { return rss[i] < rss[j] })
	first := steady[0]
	cpuSteady := (last.cpu - first.cpu) / (last.at - first.at).Seconds()
	cpuTotal := last.cpu / last.at.Seconds()
	mib := func(b uint64) string { return fmt.Sprintf("%.1f MiB", float64(b)/(1<<20)) }
	var batches int64
	if receiver != nil {
		batches = receiver.batches.Load()
	}
	return fmt.Sprintf(`hub=%s journal_rate=%d/s duration=%s samples=%d
rss_steady_median=%s rss_steady_max=%s rss_peak=%s rss_last=%s
cpu_steady=%.2f%% cpu_whole_run=%.2f%% (of one core)
hub_batches_accepted=%d
`, hubMode, rate, last.at.Round(time.Second), len(samples),
		mib(rss[len(rss)/2]), mib(rss[len(rss)-1]), mib(peak), mib(last.rss),
		100*cpuSteady, 100*cpuTotal, batches)
}

func spoolSize(dir string) string {
	var total int64
	_ = filepath.Walk(dir, func(_ string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return fmt.Sprintf("spool_bytes=%d\n", total)
}

func writeSamples(t *testing.T, path string, samples []loadSample) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	w := bufio.NewWriter(f)
	fmt.Fprintln(w, "seconds\trss_bytes\tcpu_seconds")
	for _, s := range samples {
		fmt.Fprintf(w, "%.0f\t%d\t%.2f\n", s.at.Seconds(), s.rss, s.cpu)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
}

// startLoadHub serves the real ingest handler on loopback, or returns a
// closed loopback port when mode is "down".
func startLoadHub(t *testing.T, mode, hostIDPath string) (string, *countingReceiver) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	if mode == "down" {
		_ = listener.Close()
		return "http://" + addr, nil
	}
	if mode != "up" {
		t.Fatalf("BITACORA_LOAD_HUB=%q, want up or down", mode)
	}
	tokens := &loadTokens{}
	go func() {
		// The agent writes its host ID before it sends anything.
		for {
			if data, err := os.ReadFile(hostIDPath); err == nil && len(data) > 0 {
				tokens.hostID.Store(string(trimSpace(data)))
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	receiver := &countingReceiver{}
	server := (&transport.Server{
		Tokens:      tokens,
		Idempotency: transport.NewMemoryIdempotencyStore(),
		Receiver:    receiver,
	}).NewH2CServer(addr)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "http://" + addr, receiver
}

func trimSpace(b []byte) []byte {
	for len(b) > 0 && (b[len(b)-1] == '\n' || b[len(b)-1] == ' ') {
		b = b[:len(b)-1]
	}
	return b
}

// startDockerProxy forwards GET requests to the local Docker socket, the
// subset docker-socket-proxy allows the agent. Without a socket the docker
// collector still reads cgroups, which is what it does without a proxy.
func startDockerProxy(t *testing.T) string {
	t.Helper()
	const socket = "/var/run/docker.sock"
	if _, err := os.Stat(socket); err != nil {
		t.Logf("no Docker socket (%v); docker collector runs on cgroups only", err)
		return ""
	}
	proxy := httputil.NewSingleHostReverseProxy(&url.URL{Scheme: "http", Host: "docker"})
	proxy.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "read-only", http.StatusForbidden)
			return
		}
		proxy.ServeHTTP(w, r)
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	return "http://" + listener.Addr().String()
}

// seedJournaldCursor writes the cursor of the journal's last entry to path.
// With no saved cursor the collector opens the journal with SeekTail, and on
// systemd 255 a SeekTail not followed by Previous makes every later Next
// return nothing: the collector would read no line at all and the harness
// would not measure journald. Starting from a saved cursor is what an agent
// that has read before does.
func seedJournaldCursor(t *testing.T, path string) {
	t.Helper()
	out, err := exec.Command("journalctl", "--quiet", "--lines=1", "--show-cursor").Output()
	if err != nil {
		t.Fatalf("reading the journal tail cursor: %v", err)
	}
	const marker = "-- cursor: "
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	last := lines[len(lines)-1]
	if !strings.HasPrefix(last, marker) {
		t.Fatalf("journalctl printed no cursor: %q", out)
	}
	if err := os.WriteFile(path, []byte(strings.TrimPrefix(last, marker)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// startJournalProducer writes rate lines per second to the journal through
// one long-lived systemd-cat, with varying text so nothing deduplicates.
func startJournalProducer(t *testing.T, rate int) func() {
	t.Helper()
	if rate <= 0 {
		return func() {}
	}
	cmd := exec.Command("systemd-cat", "-t", "bitacora-load")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting systemd-cat: %v", err)
	}
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(time.Second / time.Duration(rate))
		defer ticker.Stop()
		for i := 0; ; i++ {
			select {
			case <-done:
				return
			case <-ticker.C:
				if _, err := io.WriteString(stdin, "load harness line "+strconv.Itoa(i)+" container=app-"+strconv.Itoa(i%40)+" status=200 path=/api/v1/items/"+strconv.Itoa(i*7919%100000)+"\n"); err != nil {
					return
				}
			}
		}
	}()
	return func() {
		close(done)
		_ = stdin.Close()
		_ = cmd.Wait()
	}
}

func envDuration(t *testing.T, key string, fallback time.Duration) time.Duration {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return d
}

func envInt(t *testing.T, key string, fallback int) int {
	t.Helper()
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return n
}
