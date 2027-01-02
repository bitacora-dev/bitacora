package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/blackbox"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/packageexecutor"
	"github.com/bitacora-dev/bitacora/internal/pstore"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

type recordingSink struct {
	events []schema.Event
}

func (*recordingSink) Gauge(string, float64, collector.Labels) {}

func (*recordingSink) Counter(string, float64, collector.Labels) {}

func (s *recordingSink) Event(event collector.Event) {
	s.events = append(s.events, event)
}

func (*recordingSink) LogLines(string, []collector.LogLine) {}

func (*recordingSink) Inventory(collector.Inventory) {}

func TestConsumePstoreAtStartupDeliversEvents(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"dmesg-efi-100": "first crash",
		"dmesg-efi-200": "second crash",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatalf("writing pstore entry: %v", err)
		}
	}

	sink := &recordingSink{}
	now := time.Date(2026, 9, 21, 10, 0, 0, 0, time.UTC)
	consumePstoreAtStartup(sink, root, "host-a", now, pstore.Consume, func(string, ...any) {
		t.Fatal("unexpected pstore error")
	})

	if len(sink.events) != 2 {
		t.Fatalf("events delivered = %d, want 2", len(sink.events))
	}
	for index, event := range sink.events {
		if event.HostID != "host-a" || !event.TS.Equal(now) || event.Type != "kernel.crash_dump" {
			t.Fatalf("event %d = %+v", index, event)
		}
	}
	if sink.events[0].Attrs["pstore_file"] != "dmesg-efi-100" || sink.events[1].Attrs["pstore_file"] != "dmesg-efi-200" {
		t.Fatalf("events were not delivered in pstore order: %+v", sink.events)
	}
	for _, name := range []string{"dmesg-efi-100", "dmesg-efi-200"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("pstore entry %q was not removed after consumption: %v", name, err)
		}
	}
}

func TestConsumePstoreAtStartupLogsErrorsWithoutAborting(t *testing.T) {
	var logs []string
	root := t.TempDir()
	consumed := false
	consumePstoreAtStartup(&recordingSink{}, root, "host-a", time.Now(), func(gotRoot, hostID string, now time.Time) ([]schema.Event, []error) {
		if gotRoot != root || hostID != "host-a" || now.IsZero() {
			t.Fatalf("unexpected pstore consume arguments: root=%q hostID=%q now=%v", gotRoot, hostID, now)
		}
		consumed = true
		return nil, []error{errors.New("first failure"), errors.New("second failure")}
	}, func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	})

	if !consumed {
		t.Fatal("pstore was not consumed")
	}
	if !reflect.DeepEqual(logs, []string{"consuming pstore: first failure", "consuming pstore: second failure"}) {
		t.Fatalf("logs = %v, want every pstore error", logs)
	}
}

func TestConsumePstoreAtStartupAllowsCleanRoot(t *testing.T) {
	for _, test := range []struct {
		name string
		root string
	}{
		{name: "empty", root: t.TempDir()},
		{name: "missing", root: filepath.Join(t.TempDir(), "missing")},
	} {
		t.Run(test.name, func(t *testing.T) {
			sink := &recordingSink{}
			var logs []string
			consumePstoreAtStartup(sink, test.root, "host-a", time.Now(), pstore.Consume, func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			})

			if len(sink.events) != 0 || len(logs) != 0 {
				t.Fatalf("clean root produced events=%v logs=%v", sink.events, logs)
			}
		})
	}
}

func TestPackageActionRequestHasOnlyFixedOperations(t *testing.T) {
	tests := []struct {
		name      string
		operation bitacorapb.PackageOperation
		want      packageexecutor.Operation
		ok        bool
	}{
		{name: "refresh", operation: bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE, want: packageexecutor.RefreshPackageCache, ok: true},
		{name: "apply", operation: bitacorapb.PackageOperation_APPLY_PENDING_PACKAGE_UPDATES, want: packageexecutor.ApplyPendingPackageUpdates, ok: true},
		{name: "unknown", operation: bitacorapb.PackageOperation_PACKAGE_OPERATION_UNSPECIFIED},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request, ok := packageActionRequest(&bitacorapb.PendingPackageOperation{RequestId: "request-1", Operation: test.operation}, "host-a")
			if ok != test.ok || request.Operation != test.want {
				t.Fatalf("request = %+v, ok = %t", request, ok)
			}
		})
	}
}

type jobRecorder struct{ jobs []schema.Job }

func (r *jobRecorder) Job(job schema.Job) { r.jobs = append(r.jobs, job) }

func TestQueuePackageActionReportsRunningThenFailedWhenStagingFails(t *testing.T) {
	now := time.Date(2026, 12, 6, 19, 0, 0, 0, time.UTC)
	request := packageexecutor.Request{ID: "3M0zmbxLO6l_iNNksVcVRxmB", Operation: packageexecutor.RefreshPackageCache, HostID: "host-a", ExpiresAtMs: now.Add(time.Hour).UnixMilli()}

	queued := &jobRecorder{}
	if err := queuePackageAction(t.TempDir(), request, queued, now); err != nil {
		t.Fatalf("queueing a hub-issued base64url ID: %v", err)
	}
	if len(queued.jobs) != 1 || queued.jobs[0].Status != schema.JobRunning || queued.jobs[0].ID != request.ID {
		t.Fatalf("queued jobs = %+v, want one running job", queued.jobs)
	}

	// A request directory that cannot be created: the order was consumed, so
	// the hub must see a terminal job rather than wait on it forever.
	blocker := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(blocker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	failed := &jobRecorder{}
	if err := queuePackageAction(filepath.Join(blocker, "requests"), request, failed, now); err == nil {
		t.Fatal("staging into an impossible directory succeeded")
	}
	if len(failed.jobs) != 1 || failed.jobs[0].Status != schema.JobFailed || failed.jobs[0].FinishedAt.IsZero() {
		t.Fatalf("failed jobs = %+v, want one terminal failed job", failed.jobs)
	}
	if err := failed.jobs[0].Validate(); err != nil {
		t.Fatalf("failed job is not valid: %v", err)
	}
}

func TestActionConfigurationDisabledEvent(t *testing.T) {
	tests := []struct {
		name string
		err  error
	}{
		{name: "unreadable file", err: errors.New("opening action configuration: permission denied")},
		{name: "malformed JSON", err: errors.New("decoding action configuration: unexpected end of JSON input")},
		{name: "unknown field", err: errors.New("decoding action configuration: json: unknown field \"unexpected\"")},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			event, ok := actionConfigurationDisabledEvent("host-a", "/etc/bitacora/actions.json", test.err, time.Unix(100, 0))
			if !ok {
				t.Fatal("failed action configuration must emit an event")
			}
			if event.Type != "agent.action_configuration_disabled" || event.Severity != schema.SeverityWarn {
				t.Fatalf("unexpected event identity: %+v", event)
			}
			if event.Attrs["path"] != "/etc/bitacora/actions.json" || event.Attrs["reason"] != test.err.Error() {
				t.Fatalf("event did not preserve diagnostic context: %+v", event.Attrs)
			}
		})
	}

	if _, ok := actionConfigurationDisabledEvent("host-a", "/etc/bitacora/actions.json", nil, time.Unix(100, 0)); ok {
		t.Fatal("missing action configuration is normal and must not emit an event")
	}
}

func TestBlackboxFailureEventMakesDegradationVisible(t *testing.T) {
	err := errors.New("permission denied")
	event := blackboxFailureEvent("host-a", "/var/lib/bitacora/blackbox.dat", "start", err, time.Unix(100, 0))

	if event.Type != "agent.blackbox_recorder_degraded" || event.Severity != schema.SeverityWarn {
		t.Fatalf("unexpected event identity: %+v", event)
	}
	if event.Attrs["path"] != "/var/lib/bitacora/blackbox.dat" || event.Attrs["stage"] != "start" || event.Attrs["reason"] != err.Error() {
		t.Fatalf("event did not preserve diagnostic context: %+v", event.Attrs)
	}
}

func TestRunBlackboxWritesFileReadableByBitaAndStops(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the bita command against a real 1 Hz blackbox recorder")
	}

	path := filepath.Join(t.TempDir(), "blackbox.dat")
	stop := make(chan struct{})
	done := make(chan error, 1)
	go func() { done <- runBlackbox(stop, path, nil) }()

	deadline := time.Now().Add(3 * time.Second)
	for {
		samples, err := blackbox.Dump(path)
		if err == nil && len(samples) > 0 {
			break
		}
		if time.Now().After(deadline) {
			close(stop)
			<-done
			t.Fatalf("blackbox did not record a sample by the deadline: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}

	close(stop)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("blackbox runner returned an error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blackbox runner did not stop after its stop channel closed")
	}

	output, err := exec.Command("go", "run", "../bita", "blackbox", "dump", path).CombinedOutput()
	if err != nil {
		t.Fatalf("bita blackbox dump failed: %v\n%s", err, output)
	}
	if !strings.Contains(string(output), "1 sample(s)") {
		t.Fatalf("bita did not read the agent-written blackbox file: %s", output)
	}
}

func TestReadToken_PrefersTokenFile(t *testing.T) {
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("from-file\n"), 0o600); err != nil {
		t.Fatalf("unexpected error writing token file: %v", err)
	}

	token, err := readToken(tokenFile, "from-env")
	if err != nil {
		t.Fatalf("unexpected error reading token: %v", err)
	}
	if token != "from-file" {
		t.Fatalf("expected token file value, got %q", token)
	}
}

func TestParseConfig_UsesHubURLFlagAndTokenFileWithoutPlainTokenFlag(t *testing.T) {
	t.Setenv("BITACORA_HUB_URL", "")
	t.Setenv("BITACORA_TOKEN", "")
	t.Setenv("BITACORA_TOKEN_FILE", "")

	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("secret-token\n"), 0o600); err != nil {
		t.Fatalf("unexpected error writing token file: %v", err)
	}

	oldArgs := os.Args
	oldCommandLine := flag.CommandLine
	t.Cleanup(func() {
		os.Args = oldArgs
		flag.CommandLine = oldCommandLine
	})
	os.Args = []string{"bitacora-agent", "-hub-url=http://127.0.0.1:8081", "-token-file=" + tokenFile}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)

	cfg, err := parseConfig()
	if err != nil {
		t.Fatalf("unexpected error parsing config: %v", err)
	}
	if cfg.hubURL != "http://127.0.0.1:8081" {
		t.Fatalf("expected hub URL from flag, got %q", cfg.hubURL)
	}
	if cfg.token != "secret-token" {
		t.Fatalf("expected token from file, got %q", cfg.token)
	}
	if flag.Lookup("token") != nil {
		t.Fatal("plain -token flag must not exist")
	}
}

func TestParseConfig_RejectsHubURLWithoutTokenSource(t *testing.T) {
	t.Setenv("BITACORA_HUB_URL", "")
	t.Setenv("BITACORA_TOKEN", "")
	t.Setenv("BITACORA_TOKEN_FILE", "")

	oldArgs := os.Args
	oldCommandLine := flag.CommandLine
	t.Cleanup(func() {
		os.Args = oldArgs
		flag.CommandLine = oldCommandLine
	})
	os.Args = []string{"bitacora-agent", "-hub-url=http://127.0.0.1:8081"}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)

	if _, err := parseConfig(); err == nil {
		t.Fatal("expected hub URL without token source to be rejected")
	}
}

func TestBuildRegistryIncludesProductionCollectors(t *testing.T) {
	reg := buildRegistry(nil)
	want := []string{"cpu", "cpuconsumers", "diskarray", "diskio", "docker", "hostvitals", "hwidentity", "hwmon", "job-spool", "journald", "memory", "network", "operations", "package-actions", "pkgupdates", "public_surface", "scheduledjobs", "shares", "shareusage", "systemd", "unraid_user_scripts", "ups", "users", "vm"}
	if got := reg.Names(); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected production collector catalog: got %v, want %v", got, want)
	}
}

// The docker collector's metadata client only exists when it is handed a
// proxy URL, and until this was wired the agent resolved every collector
// with an empty Config — so the socket-proxy path was unreachable in
// production no matter what the operator deployed.
func TestParseConfig_ReadsDockerSocketProxyURL(t *testing.T) {
	t.Setenv("BITACORA_HUB_URL", "")
	t.Setenv("BITACORA_TOKEN", "")
	t.Setenv("BITACORA_TOKEN_FILE", "")
	t.Setenv("BITACORA_DOCKER_SOCKET_PROXY_URL", "http://127.0.0.1:2375")

	oldArgs := os.Args
	oldCommandLine := flag.CommandLine
	t.Cleanup(func() {
		os.Args = oldArgs
		flag.CommandLine = oldCommandLine
	})
	os.Args = []string{"bitacora-agent"}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)

	cfg, err := parseConfig()
	if err != nil {
		t.Fatalf("unexpected error parsing config: %v", err)
	}
	if cfg.dockerProxyURL != "http://127.0.0.1:2375" {
		t.Fatalf("expected the docker-socket-proxy URL from the environment, got %q", cfg.dockerProxyURL)
	}
}

// No proxy deployed is a supported degraded mode (ADR-0005), not a
// startup error.
func TestParseConfig_DockerSocketProxyURLIsOptional(t *testing.T) {
	t.Setenv("BITACORA_HUB_URL", "")
	t.Setenv("BITACORA_TOKEN", "")
	t.Setenv("BITACORA_TOKEN_FILE", "")
	t.Setenv("BITACORA_DOCKER_SOCKET_PROXY_URL", "")

	oldArgs := os.Args
	oldCommandLine := flag.CommandLine
	t.Cleanup(func() {
		os.Args = oldArgs
		flag.CommandLine = oldCommandLine
	})
	os.Args = []string{"bitacora-agent"}
	flag.CommandLine = flag.NewFlagSet(os.Args[0], flag.ContinueOnError)

	cfg, err := parseConfig()
	if err != nil {
		t.Fatalf("a missing docker-socket-proxy must not fail startup: %v", err)
	}
	if cfg.dockerProxyURL != "" {
		t.Fatalf("expected no proxy URL, got %q", cfg.dockerProxyURL)
	}
}
