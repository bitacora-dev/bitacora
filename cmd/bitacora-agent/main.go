// bitacora-agent is the per-host daemon (ADR-0002). On startup it probes
// the host's capabilities, sends the resulting manifest to the hub
// (ADR-0004), resolves which collectors can actually run given what's
// available, and starts them.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bitacora-dev/bitacora/internal/agentactions"
	"github.com/bitacora-dev/bitacora/internal/agentbuffer"
	"github.com/bitacora-dev/bitacora/internal/blackbox"
	"github.com/bitacora-dev/bitacora/internal/capabilities"
	"github.com/bitacora-dev/bitacora/internal/collector"
	"github.com/bitacora-dev/bitacora/internal/collector/cpu"
	"github.com/bitacora-dev/bitacora/internal/collector/cpuconsumers"
	"github.com/bitacora-dev/bitacora/internal/collector/diskarray"
	"github.com/bitacora-dev/bitacora/internal/collector/diskio"
	"github.com/bitacora-dev/bitacora/internal/collector/docker"
	"github.com/bitacora-dev/bitacora/internal/collector/hostvitals"
	"github.com/bitacora-dev/bitacora/internal/collector/hwidentity"
	"github.com/bitacora-dev/bitacora/internal/collector/hwmon"
	"github.com/bitacora-dev/bitacora/internal/collector/jobspool"
	"github.com/bitacora-dev/bitacora/internal/collector/journald"
	"github.com/bitacora-dev/bitacora/internal/collector/memory"
	"github.com/bitacora-dev/bitacora/internal/collector/network"
	"github.com/bitacora-dev/bitacora/internal/collector/operations"
	"github.com/bitacora-dev/bitacora/internal/collector/packageactions"
	"github.com/bitacora-dev/bitacora/internal/collector/pkgupdates"
	"github.com/bitacora-dev/bitacora/internal/collector/publicsurface"
	"github.com/bitacora-dev/bitacora/internal/collector/scheduledjobs"
	"github.com/bitacora-dev/bitacora/internal/collector/shares"
	"github.com/bitacora-dev/bitacora/internal/collector/shareusage"
	systemdunits "github.com/bitacora-dev/bitacora/internal/collector/systemd"
	"github.com/bitacora-dev/bitacora/internal/collector/unraiduserscripts"
	"github.com/bitacora-dev/bitacora/internal/collector/ups"
	"github.com/bitacora-dev/bitacora/internal/collector/users"
	"github.com/bitacora-dev/bitacora/internal/collector/vm"
	"github.com/bitacora-dev/bitacora/internal/packageexecutor"
	"github.com/bitacora-dev/bitacora/internal/pstore"
	"github.com/bitacora-dev/bitacora/internal/resourcebudget"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
	"github.com/oklog/ulid/v2"
)

// agentVersion is set at build time via -ldflags; "dev" outside a release build.
var agentVersion = "dev"

// DefaultBlackboxPath is the durable mmap-backed ring required by ADR-0011.
// It is kept with the agent's other persistent state, inside the directory
// ADR-0005 permits the unprivileged daemon to write.
const DefaultBlackboxPath = "/var/lib/bitacora/blackbox.dat"

func main() {
	// Enrollment is an installer step, not a daemon mode: it is handled
	// before any collector, buffer or hub client is built, and it exits.
	if len(os.Args) > 1 && os.Args[1] == "enroll" {
		if err := runEnroll(os.Args[2:], os.Stdin, os.Stdout, os.Stderr); err != nil {
			fmt.Fprintf(os.Stderr, "bitacora-agent enroll: %v\n", err)
			os.Exit(enrollExitCode(err))
		}
		return
	}

	logger := log.New(os.Stderr, "bitacora-agent: ", log.LstdFlags)
	cfg, err := parseConfig()
	if err != nil {
		logger.Printf("config: %v", err)
		os.Exit(2)
	}
	allowlist, actionConfigErr := agentactions.LoadAllowlist(cfg.actionsFile)
	if actionConfigErr != nil {
		logger.Printf("action configuration: %v", actionConfigErr)
		// Actions are an optional, default-disabled capability. Keep the agent
		// running with an empty allowlist so telemetry remains available.
		allowlist = agentactions.Allowlist{}
	}
	actions := agentactions.NewManager(allowlist, logger.Printf)

	prof, err := startProfiling(cfg.profileDir)
	if err != nil {
		logger.Printf("profiling: %v", err)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hostID, err := schema.LoadOrCreateHostID(cfg.hostIDPath)
	if err != nil {
		logger.Printf("loading host_id: %v", err)
		os.Exit(1)
	}
	hostname, err := os.Hostname()
	if err != nil {
		hostname = "unknown"
	}
	host := &collector.HostInfo{ID: hostID, Hostname: hostname}

	detectCfg := capabilities.DefaultConfig
	detectCfg.PubliclyExposed = os.Getenv("BITACORA_PUBLIC_EXPOSED") == "1"
	manifest := capabilities.Detect(detectCfg, hostID, hostname, agentVersion, time.Now())
	// Delivered in the background, retried until the hub accepts it and
	// re-sent hourly (ADR-0004): a hub that is down at agent start, or whose
	// data is reset later, still gets the manifest without a restart.
	if reporter := newManifestReporter(manifest, cfg, logger); reporter != nil {
		go reporter.Run(ctx)
	}

	rt := collector.Runtime{}
	reg := buildRegistry(rt.RequestCollection, allowlist)

	buffer, err := agentbuffer.Open(cfg.spoolDir)
	if err != nil {
		logger.Printf("opening outbound buffer: %v", err)
		os.Exit(1)
	}
	defer buffer.Close()

	// Resolve hands one flat Config to every collector, so the keys are
	// global by design. docker and pkgupdates both read this one: until it
	// was passed here, every collector got an empty Config and the
	// docker-socket-proxy path could not be reached in production at all,
	// whatever the operator had deployed.
	regs, disabled := reg.Resolve(ctx, collector.Config{
		"docker_socket_proxy_url":    cfg.dockerProxyURL,
		"action_config_unknown":      actionConfigErr != nil,
		scheduledjobs.ConfigKey:      cfg.scheduledJobsFile,
		jobspool.ConfigKey:           cfg.jobSpoolDir,
		systemdunits.CursorConfigKey: cfg.systemdCursorFile,
		journald.CursorConfigKey:     cfg.journaldCursorFile,
	}, host, manifest.Available())
	if cfg.hubURL == "" {
		logger.Printf("sending to no configured hub as %s, %d collectors enabled; telemetry will remain buffered locally", hostID, len(regs))
	} else {
		logger.Printf("sending to %s as %s, %d collectors enabled", cfg.hubURL, hostID, len(regs))
	}

	sink := agentbuffer.NewSink(hostID, buffer, agentbuffer.WithLogger(logger.Printf))
	consumePstoreAtStartup(sink, pstore.DefaultRoot, hostID, time.Now(), pstore.Consume, logger.Printf)
	if cfg.hubURL != "" {
		client := &transport.Client{BaseURL: cfg.hubURL, Token: cfg.token}
		var intentMu sync.Mutex
		intents := packageIntentProcessor{
			requestDir: packageexecutor.DefaultRequestDir,
			hostID:     hostID,
			allowlist:  allowlist,
			detect:     agentactions.DetectExecutor,
			claim:      client.ClaimPackageOrder,
			sink:       sink,
			mu:         &intentMu,
			now:        time.Now,
			logf:       logger.Printf,
		}
		// The ingest response handler only stages the intent and wakes the
		// worker below; claiming (an HTTP call) never runs on the flush path.
		wakeIntents := make(chan struct{}, 1)
		client.OnResponse = func(response *bitacorapb.IngestResponse) {
			order := response.GetPendingPackageOperation()
			if order == nil || actions.Handle(order) != agentactions.DecisionAccepted {
				return
			}
			request, ok := packageActionRequest(order, hostID)
			if !ok {
				return
			}
			intentMu.Lock()
			err := packageexecutor.StageIntent(packageexecutor.DefaultRequestDir, request)
			intentMu.Unlock()
			if err != nil {
				logger.Printf("staging package intent: %v", err)
				return
			}
			select {
			case wakeIntents <- struct{}{}:
			default:
			}
		}
		go func() {
			ticker := time.NewTicker(agentactions.MaxPendingPollInterval)
			defer ticker.Stop()
			tick := func() {
				// Expiry only touches claimed orders, which the hub never
				// offers again and StageIntent refuses, so it needs no lock.
				if err := expireUnstartedPackageOrders(packageexecutor.DefaultRequestDir, packageexecutor.DefaultResultDir, hostID, time.Now(), sink); err != nil {
					logger.Printf("expiring unstarted package operations: %v", err)
				}
				intents.processStaged(ctx)
			}
			tick()
			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					tick()
				case <-wakeIntents:
					intents.processStaged(ctx)
				}
			}
		}()

		flushOptions := agentbuffer.FlushOptions{
			PollInterval: actions.PollInterval,
		}
		// Disabled hosts retain the pre-ADR-0022 behaviour: no empty ingest
		// polls and therefore no added cadence or network cost.
		if actions.Enabled() {
			flushOptions.Poll = agentbuffer.TransportPoller(client, hostID)
		}
		go sink.Run(ctx, agentbuffer.TransportSender(client, hostID), flushOptions)
	} else {
		logger.Printf("hub URL is not configured; telemetry will remain buffered locally")
	}
	if event, ok := actionConfigurationDisabledEvent(hostID, cfg.actionsFile, actionConfigErr, time.Now()); ok {
		sink.Event(event)
	}
	collector.EmitDisabledEvents(sink, hostID, disabled, time.Now())

	startCollectors(ctx, &rt, regs, sink, hostID, logger.Printf)
	defer rt.Close()
	go func() {
		monitor := resourcebudget.Monitor{HostID: hostID, Sink: sink}
		if err := monitor.Run(ctx, os.Getpid(), 10*time.Second); err != nil {
			logger.Printf("resource budget monitor: %v", err)
		}
	}()
	go func() {
		syncFailureReported := false
		err := runBlackbox(ctx.Done(), cfg.blackboxPath, func(err error) {
			logger.Printf("blackbox recorder sync: %v", err)
			if syncFailureReported {
				return
			}
			syncFailureReported = true
			sink.Event(blackboxFailureEvent(hostID, cfg.blackboxPath, "sync", err, time.Now()))
		})
		if err != nil {
			logger.Printf("blackbox recorder disabled: %v", err)
			sink.Event(blackboxFailureEvent(hostID, cfg.blackboxPath, "start", err, time.Now()))
		}
	}()

	<-ctx.Done()
	if err := prof.Stop(); err != nil {
		logger.Printf("writing profiles: %v", err)
	}
}

// startCollectors is the only way main starts the collector runtime: it
// wires the sink and the lifecycle reporter before Start, so a collector
// that fails, times out, is disabled or recovers at runtime leaves a journal
// line and an agent.collector_* event instead of nothing (ADR-0007).
func startCollectors(ctx context.Context, rt *collector.Runtime, regs []collector.Registration, sink collector.Sink, hostID string, logf func(string, ...any)) {
	sink.Event(schema.Event{ID: ulid.Make().String(), TS: time.Now(), HostID: hostID, Source: "agent", Type: "agent.started", Severity: schema.SeverityInfo, Title: "Agent started", Schema: schema.CurrentSchemaVersion})
	rt.Sink = sink
	rt.Events = &collector.EventReporter{
		Sink:   sink,
		HostID: hostID,
		Logf:   logf,
		Now:    time.Now,
	}
	rt.Start(ctx, regs)
}

type pstoreConsumer func(root, hostID string, now time.Time) ([]schema.Event, []error)

// consumePstoreAtStartup recovers kernel crash dumps before collectors start.
// pstore errors are diagnostic failures, so they must not prevent the agent
// from starting its normal telemetry collection.
func consumePstoreAtStartup(sink collector.Sink, root, hostID string, now time.Time, consume pstoreConsumer, logf func(string, ...any)) {
	events, errs := consume(root, hostID, now)
	for _, event := range events {
		sink.Event(event)
	}
	for _, err := range errs {
		logf("consuming pstore: %v", err)
	}
}

// runBlackbox owns the recorder for the lifetime of one agent process. It is
// intentionally outside collector.Runtime: ADR-0011 requires this diagnostic
// path to keep recording even when collectors or their outbound sink degrade.
func runBlackbox(stop <-chan struct{}, path string, onSyncError func(error)) error {
	recorder, err := blackbox.Open(path, blackbox.DefaultCapacity)
	if err != nil {
		return err
	}

	sampler, err := blackbox.NewSampler("/proc", "/sys")
	if err != nil {
		_ = recorder.Close()
		return err
	}

	blackbox.Run(
		blackbox.SystemClock{},
		sampler,
		recorder,
		blackbox.DefaultSampleInterval,
		blackbox.DefaultSyncInterval,
		onSyncError,
	)(stop)
	return recorder.Close()
}

// blackboxFailureEvent makes a recorder that cannot start or flush visible in
// the timeline while allowing the rest of the agent to continue running.
func blackboxFailureEvent(hostID, path, stage string, err error, now time.Time) schema.Event {
	return schema.Event{
		ID:       ulid.Make().String(),
		TS:       now,
		HostID:   hostID,
		Source:   "agent",
		Type:     "agent.blackbox_recorder_degraded",
		Severity: schema.SeverityWarn,
		Title:    fmt.Sprintf("blackbox recorder %s failed: %v", stage, err),
		Attrs:    schema.Labels{"path": path, "stage": stage, "reason": err.Error()},
		Schema:   schema.CurrentSchemaVersion,
	}
}

// actionConfigurationDisabledEvent makes a failed optional action configuration
// visible once during startup. The configuration is loaded only at startup, so
// emitting here avoids repeating the same event during normal collection cycles.
func actionConfigurationDisabledEvent(hostID, path string, loadErr error, now time.Time) (schema.Event, bool) {
	if loadErr == nil {
		return schema.Event{}, false
	}
	return schema.Event{
		ID:       ulid.Make().String(),
		TS:       now,
		HostID:   hostID,
		Source:   "agent",
		Type:     "agent.action_configuration_disabled",
		Severity: schema.SeverityWarn,
		Title:    fmt.Sprintf("action configuration %q disabled: %v", path, loadErr),
		Attrs:    schema.Labels{"path": path, "reason": loadErr.Error()},
		Schema:   schema.CurrentSchemaVersion,
	}, true
}

// highFrequencyInterval is ADR-0007's high-frequency class (CPU, RAM, load,
// network: 10 s) and highFrequencyTimeout its hard-timeout cap. ADR-0007
// rule 2 (docs/adr/0007-interfaz-collector.md, "Timeout duro") cancels a
// Collect at min(interval × 0.8, configured timeout), so 8 s is the most the
// ADR allows for this class; the 5 s these collectors were registered with
// was a value of this file, not of the ADR (ADR-0036). It gives a loaded
// host 60 % more headroom before a timeout counts; it is not a fix for the
// unproven cause of the timeouts seen in production.
const (
	highFrequencyInterval = 10 * time.Second
	highFrequencyTimeout  = highFrequencyInterval * 8 / 10
)

func buildRegistry(requestCollection func(string), actionLists ...agentactions.Allowlist) collector.Registry {
	reg := collector.Registry{}
	actions := agentactions.Allowlist{}
	if len(actionLists) > 0 {
		actions = actionLists[0]
	}
	reg.Register(cpu.New(), highFrequencyInterval, highFrequencyTimeout)
	reg.Register(memory.New(), highFrequencyInterval, highFrequencyTimeout)
	// diskio, like network, reports raw cumulative counters the hub
	// differentiates, so it shares their 10s cadence: a rate needs
	// consecutive samples close enough to say what the disks do now.
	reg.Register(diskio.New(), highFrequencyInterval, highFrequencyTimeout)
	reg.Register(hostvitals.New(), highFrequencyInterval, highFrequencyTimeout)
	// network runs at the same 10s cadence as cpu and memory, not the 30s
	// it used to: the traffic panel derives a rate from consecutive
	// samples, so a third of the resolution meant a third of the detail
	// and, over a 15-minute window, fewer samples than the frontend chart
	// needs to draw a line instead of loose dots. The extra cost is a
	// second /proc/net/dev read, and it is more than paid back by only
	// reporting device-backed interfaces now (two on a typical Docker
	// host, not nineteen): fewer metrics per cycle than before even at
	// three times the frequency. The VPN inventory in the same collector
	// keeps its own 30s cadence — see vpnReportInterval.
	reg.Register(network.New(), highFrequencyInterval, highFrequencyTimeout)
	reg.Register(docker.New(), 30*time.Second, 10*time.Second)
	// Who is consuming the CPU (ADR-0033): one /proc/stat read and at most
	// 512 small cpu.stat reads, in ADR-0007's 30s class with docker.
	reg.Register(cpuconsumers.New(), 30*time.Second, 10*time.Second)
	reg.Register(journald.New(), highFrequencyInterval, highFrequencyTimeout)
	reg.Register(publicsurface.New(), 5*time.Minute, 30*time.Second)
	reg.Register(shares.New(), 5*time.Minute, 10*time.Second)
	reg.Register(users.New(), 5*time.Minute, 10*time.Second)
	// One small file read; the declaration changes by hand, so a 5-minute
	// cadence keeps the hub's copy fresh without measurable cost (ADR-0030).
	reg.Register(scheduledjobs.New(), 5*time.Minute, 10*time.Second)
	reg.Register(ups.New(), time.Minute, 10*time.Second)
	// The VM collector shares docker's 30s cadence rather than the shares'
	// 5 minutes: it reports a cumulative CPU counter the hub differentiates
	// into a percentage, and a rate needs consecutive samples close enough
	// together for the panel to say what a VM is doing *now*. Its cost is
	// one UNIX-socket round trip plus one info call per domain, which is
	// the same order as docker's cgroup reads.
	reg.Register(vm.New(), 30*time.Second, 10*time.Second)
	reg.Register(hwidentity.New(), 5*time.Minute, 10*time.Second)
	reg.Register(hwmon.New(), highFrequencyInterval, highFrequencyTimeout)
	reg.Register(diskarray.New(), 5*time.Minute, 10*time.Second)
	// shareusage walks share directories (like `du -sh`), which can take
	// minutes on large media shares — ADR-0016 calls for a low-frequency
	// "once a day" job, not the same cadence as cheap collectors.
	reg.Register(shareusage.New(), 24*time.Hour, time.Minute)
	// pkgupdates' UnRaid-plugin and Docker-image sources each make a real
	// network round-trip per item — a long interval avoids hammering
	// third-party plugin sources and container registries on every cycle,
	// same reasoning as shareusage's cadence above.
	reg.Register(pkgupdates.New(pkgupdates.ActionAvailability{RefreshPackageCache: actions.RefreshPackageCache, ApplyPendingPackageUpdates: actions.ApplyPendingPackageUpdates, PackageCacheMaxAgeSeconds: actions.PackageCacheMaxAgeSeconds}), 6*time.Hour, 2*time.Minute)
	// The privileged helper writes terminal results here; this collector only
	// reads them and turns them into the job update and output log lines.
	// Importing a result fsyncs every output line into the buffer, so allow
	// the most the runtime permits for a 5s interval (80%).
	reg.Register(packageactions.New(requestCollection), 5*time.Second, 4*time.Second)
	// bitacora-run spools finished jobs here while the agent socket is not
	// served (ADR-0010). Listing an empty directory is the whole cost.
	reg.Register(jobspool.New(), 5*time.Second, 2*time.Second)
	// The operations outbox is producer-owned and append-only; importing it is
	// cheap and gives scheduled backups a real end-to-end path to the hub.
	reg.Register(operations.New(), 15*time.Second, 5*time.Second)
	// systemd timers and services over the system bus, read-only (ADR-0031).
	// One list call plus one small Timer read per timer per cycle; units
	// are re-read in full only when their state changes. Do not let it and
	// operations watch the same unit: their Job IDs differ, so every run
	// would be stored twice.
	reg.Register(systemdunits.New(), 30*time.Second, 10*time.Second)
	// The Unraid User Scripts plugin's scripts, read-only (ADR-0034): file
	// stats every 60 s, re-reading only what changed; registered only on an
	// Unraid host with the plugin (jobs.unraid_user_scripts).
	reg.Register(unraiduserscripts.New(), unraiduserscripts.Interval, unraiduserscripts.Timeout)
	return reg
}

// queuePackageAction stages a validated request for the systemd path helper
// and reports the job as running. If staging fails, the order has already
// been consumed and will not be delivered again, so the job is reported as
// failed at once instead of leaving the hub waiting on it.
func queuePackageAction(dir string, request packageexecutor.Request, jobs interface{ Job(schema.Job) }, now time.Time) error {
	job := schema.Job{ID: request.ID, JobName: string(request.Operation), HostID: request.HostID, StartedAt: now, Status: schema.JobRunning, Trigger: "systemd-path", Schema: schema.CurrentSchemaVersion}
	if err := packageexecutor.Enqueue(dir, request); err != nil {
		job.Status, job.ExitCode, job.FinishedAt = schema.JobFailed, schema.KnownExitCode(1), now
		jobs.Job(job)
		return err
	}
	jobs.Job(job)
	return nil
}

func packageActionRequest(order *bitacorapb.PendingPackageOperation, hostID string) (packageexecutor.Request, bool) {
	if order == nil || order.GetRequestId() == "" || hostID == "" {
		return packageexecutor.Request{}, false
	}
	var operation packageexecutor.Operation
	switch order.GetOperation() {
	case bitacorapb.PackageOperation_REFRESH_PACKAGE_CACHE:
		operation = packageexecutor.RefreshPackageCache
	case bitacorapb.PackageOperation_APPLY_PENDING_PACKAGE_UPDATES:
		operation = packageexecutor.ApplyPendingPackageUpdates
	default:
		return packageexecutor.Request{}, false
	}
	return packageexecutor.Request{ID: order.GetRequestId(), Operation: operation, HostID: hostID, ExpiresAtMs: order.GetExpiresAtMs()}, true
}

type config struct {
	hubURL       string
	token        string
	tokenFile    string
	spoolDir     string
	hostIDPath   string
	actionsFile  string
	blackboxPath string
	// dockerProxyURL is the read-only docker-socket-proxy base URL
	// (ADR-0005: the agent is never in the docker group). Empty means no
	// proxy is deployed, which is a supported degraded mode, not a fault:
	// the docker collector keeps reporting cgroup metrics and simply has
	// no container names, state or health to report.
	dockerProxyURL string
	// scheduledJobsFile is the operator's declaration of the jobs to watch
	// (ADR-0030). A missing file simply means nothing is declared.
	scheduledJobsFile string
	// jobSpoolDir is where bitacora-run spools finished jobs while the agent
	// socket is unavailable (ADR-0010).
	jobSpoolDir string
	// systemdCursorFile is where the systemd collector remembers which
	// timer-triggered invocations it already reported as jobs (ADR-0031).
	systemdCursorFile string
	// journaldCursorFile is where the journald collector persists its read
	// position.
	journaldCursorFile string
	// profileDir enables the opt-in, file-only profiling hook (see
	// profile.go). Empty, the default, means no profiling at all.
	profileDir string
}

func parseConfig() (config, error) {
	var cfg config
	flag.StringVar(&cfg.hubURL, "hub-url", os.Getenv("BITACORA_HUB_URL"), "hub base URL")
	flag.StringVar(&cfg.tokenFile, "token-file", os.Getenv("BITACORA_TOKEN_FILE"), "path to the ingestion bearer token")
	flag.StringVar(&cfg.spoolDir, "spool-dir", agentbuffer.DefaultOutboundDir, "outbound buffer directory")
	flag.StringVar(&cfg.hostIDPath, "host-id-path", schema.DefaultHostIDPath, "path to the persistent host ID")
	flag.StringVar(&cfg.actionsFile, "actions-file", os.Getenv("BITACORA_ACTIONS_FILE"), "path to local package action allowlist")
	flag.StringVar(&cfg.blackboxPath, "blackbox-path", DefaultBlackboxPath, "path to the persistent blackbox recorder")
	flag.StringVar(&cfg.dockerProxyURL, "docker-socket-proxy-url", os.Getenv("BITACORA_DOCKER_SOCKET_PROXY_URL"), "read-only docker-socket-proxy base URL, e.g. http://127.0.0.1:2375")
	flag.StringVar(&cfg.scheduledJobsFile, "scheduled-jobs-file", scheduledJobsDefault(), "path to the scheduled job declaration (YAML)")
	flag.StringVar(&cfg.jobSpoolDir, "job-spool-dir", jobSpoolDefault(), "directory where bitacora-run spools finished jobs")
	flag.StringVar(&cfg.systemdCursorFile, "systemd-cursor-file", systemdunits.DefaultCursorPath, "file where the systemd collector records the timer invocations already reported as jobs")
	flag.StringVar(&cfg.journaldCursorFile, "journald-cursor-file", journald.DefaultCursorPath, "file where the journald collector persists its read position")
	flag.StringVar(&cfg.profileDir, "profile-dir", os.Getenv("BITACORA_PROFILE_DIR"), "existing directory to write CPU/heap profiles and a memory report into at shutdown; empty (default) disables profiling")
	flag.Parse()

	token, err := readToken(cfg.tokenFile, os.Getenv("BITACORA_TOKEN"))
	if err != nil {
		return config{}, err
	}
	cfg.token = token
	if cfg.hubURL != "" && cfg.token == "" {
		return config{}, fmt.Errorf("hub URL requires BITACORA_TOKEN or -token-file")
	}
	return cfg, nil
}

func readToken(path, fallback string) (string, error) {
	if path == "" {
		return strings.TrimSpace(fallback), nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading token file %s: %w", path, err)
	}
	return strings.TrimSpace(string(data)), nil
}

// newManifestReporter returns the manifest's delivery loop, or nil when no
// hub is configured.
func newManifestReporter(m capabilities.Manifest, cfg config, logger *log.Logger) *capabilities.Reporter {
	if cfg.hubURL == "" {
		return nil
	}
	return &capabilities.Reporter{
		Sender:   &capabilities.Client{BaseURL: cfg.hubURL, Token: cfg.token},
		Manifest: m,
		Logf:     logger.Printf,
	}
}

// scheduledJobsDefault is the declaration path: the environment override if
// set, otherwise the ADR-0030 location under /etc/bitacora.
func scheduledJobsDefault() string {
	if v := os.Getenv("BITACORA_SCHEDULED_JOBS_FILE"); v != "" {
		return v
	}
	return scheduledjobs.DefaultPath
}

// jobSpoolDefault is the jobs spool directory: the environment override if
// set, otherwise the directory bitacora-run writes to by default.
func jobSpoolDefault() string {
	if v := os.Getenv("BITACORA_JOB_SPOOL_DIR"); v != "" {
		return v
	}
	return jobspool.DefaultDir
}
