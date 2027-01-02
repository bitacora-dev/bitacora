// bitacora-hub ingests, stores, evaluates alerts and serves the read API,
// the web UI (ADR-0002) and the agent-facing ingest endpoint (ADR-0008) —
// all in the same process, over the same listener.
//
// Registering an ingest token for a host is normally done from the web UI
// ("Añadir servidor", POST /v1/hosts). This flag is the offline equivalent
// for when the UI isn't reachable — for instance before any device has
// been paired:
//
//	printf '%s\n' '<host_id>:<token-en-texto-plano>' | bitacora-hub -data-dir=/var/lib/bitacora -add-token=-
//	bitacora-hub -data-dir=/var/lib/bitacora -add-token-file=/root/token-spec
//
// Passing the value directly (-add-token=<host_id>:<token>) still works but is
// deprecated: it shows in the process list.
//
// Both paths write the token's Argon2id hash to the same persistent
// SQLite token store; -add-token exits without starting the server.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"github.com/bitacora-dev/bitacora/internal/actionconfirm"
	"github.com/bitacora-dev/bitacora/internal/agentkit"
	"github.com/bitacora-dev/bitacora/internal/hubapi"
	"github.com/bitacora-dev/bitacora/internal/hubauth"
	"github.com/bitacora-dev/bitacora/internal/hubpipeline"
	"github.com/bitacora-dev/bitacora/internal/ingestreceiver"
	"github.com/bitacora-dev/bitacora/internal/logstore"
	"github.com/bitacora-dev/bitacora/internal/metricstore"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/internal/transport/sqlitetokenstore"
	"github.com/bitacora-dev/bitacora/internal/websecurity"
	"github.com/bitacora-dev/bitacora/internal/webui"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "auth" {
		if err := runLocalAuthCommand(os.Args[2:], os.Stdin, os.Stdout); err != nil {
			log.Fatal(err)
		}
		return
	}
	addr := flag.String("addr", "127.0.0.1:8081", "listen address (ADR-0002: agent talks to hub here by default)")
	dataDir := flag.String("data-dir", "/var/lib/bitacora", "base directory for hub data")
	extractionRulesDir := flag.String("extraction-rules-dir", hubpipeline.DefaultExtractionRulesDir, "operator extraction rules directory")
	alertRulesDir := flag.String("alert-rules-dir", hubpipeline.DefaultAlertRulesDir, "operator event alert rules directory")
	notificationsPath := flag.String("notifications", hubpipeline.DefaultNotificationsPath, "notification destinations YAML file")
	hubURL := flag.String("hub-url", "", "public hub URL used in notification deep links")
	addToken := flag.String("add-token", "", "register an ingest token and exit, without starting the server: <host_id>:<token-en-texto-plano>; use - to read it from stdin (typed on a terminal it is echoed: pipe it or use -add-token-file; a value on the command line is visible in the process list and deprecated)")
	addTokenFile := flag.String("add-token-file", "", "like -add-token, reading <host_id>:<token> from this file (keep it mode 0600)")
	agentKitDir := flag.String("agent-kit-dir", agentkit.DefaultDir, "directory holding the agent installer, archive and checksum served on /v1/agent/* (ADR-0032); when they are absent those routes answer 404")
	setupTokenTTL := flag.Duration("setup-token-ttl", hubauth.DefaultSetupTokenTTL, "lifetime of the install token printed on a start without any login source, at most 24h (ADR-0025)")
	flag.Parse()

	if err := hubauth.ValidateSetupTokenTTL(*setupTokenTTL); err != nil {
		log.Fatal(fmt.Errorf("-setup-token-ttl: %w", err))
	}
	if *addToken != "" || *addTokenFile != "" {
		spec, deprecated, err := resolveAddTokenSpec(*addToken, *addTokenFile, os.Stdin)
		if err != nil {
			log.Fatal(err)
		}
		if *addTokenFile != "" && secretFileReadableByOthers(*addTokenFile) {
			fmt.Fprintf(os.Stderr, "warning: %s is readable by group or others; it holds a credential (chmod 600)\n", *addTokenFile)
		}
		if deprecated {
			fmt.Fprintln(os.Stderr, "warning: -add-token with a value is deprecated: the token is visible to every local user in the process list. Use -add-token=- (stdin) or -add-token-file=PATH.")
		}
		if err := runAddToken(*dataDir, spec); err != nil {
			log.Fatal(err)
		}
		return
	}

	localConfig, err := hubauth.LocalConfigFromEnv()
	if err != nil {
		log.Fatal(fmt.Errorf("reading local authentication configuration: %w", err))
	}
	if err := preflightAccess(*dataDir, localConfig); err != nil {
		log.Fatal(err)
	}
	localAuth, err := hubauth.LoadLocalStore(localConfig)
	if err != nil {
		log.Fatal(fmt.Errorf("opening local authentication: %w", err))
	}
	if localAuth == nil {
		// ADR-0025: an uninitialized store is still a store. The web setup
		// writes the credential here, at the configured paths.
		localAuth = hubauth.NewLocalStore(localConfig.StatePath(), localConfig.KeyStatePath())
	}
	h, err := newHubWithOptions(*dataDir, localAuth, hubOptions{
		pipeline: hubpipeline.Config{
			ExtractionRulesDir: *extractionRulesDir,
			AlertRulesDir:      *alertRulesDir,
			NotificationsPath:  *notificationsPath,
			HubURL:             *hubURL,
		},
		agentKitDir: *agentKitDir,
	})
	if err != nil {
		log.Fatal(err)
	}
	if (agentkit.Kit{Dir: *agentKitDir}).Available() {
		log.Printf("serving the agent kit from %s (ADR-0032)", *agentKitDir)
	} else {
		log.Printf("no agent kit in %s: /v1/agent/* answer 404 and servers cannot be installed from this hub (ADR-0032)", *agentKitDir)
	}
	defer h.Close()
	if err := announceSetup(h.auth, localAuth, *setupTokenTTL, os.Stderr); err != nil {
		log.Fatal(err)
	}
	securityConfig, err := websecurity.ConfigFromEnv()
	if err != nil {
		log.Fatal(fmt.Errorf("reading trusted proxy configuration: %w", err))
	}
	hasSession := h.auth.HasSession
	if len(securityConfig.TrustedProxies) == 0 {
		log.Printf("warning: BITACORA_TRUSTED_PROXY_CIDRS is empty: the per-address throttles on failed agent and device token authentication and on agent enrollment are inactive for loopback, private and link-local peers (presumed to be a reverse proxy or tunnel) until trusted proxies are configured")
	}

	log.Printf("bitacora-hub listening on %s (data: %s)", *addr, *dataDir)
	httpSrv := &http.Server{
		Addr:    *addr,
		Handler: newServerHandler(h.handler, securityConfig, hasSession),
		// Header and idle deadlines bound slowloris and abandoned keep-alive
		// connections. ReadTimeout and WriteTimeout intentionally stay unset:
		// they cover an entire request/response and would terminate legitimate
		// long ingest bodies or future streaming responses under h2c.
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	if err := httpSrv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

// h2cUpgradeMaxBodyBytes caps the body of an HTTP/1.1 Upgrade: h2c request.
// The agent speaks h2c with prior knowledge and never upgrades, and nothing
// legitimate sends a body with an upgrade, so this only has to be a safe bound
// on what an unauthenticated caller can make the hub buffer.
const h2cUpgradeMaxBodyBytes = 64 << 10

// newServerHandler is the outermost handler of the hub listener: security
// middleware, then h2c so agents can speak HTTP/2 cleartext.
func newServerHandler(app http.Handler, cfg websecurity.Config, hasSession func(*http.Request) bool) http.Handler {
	// h2c buffers an upgrade request's whole body before any handler or
	// authentication runs, so cap it from the outside.
	return transport.LimitH2CUpgradeBody(
		h2c.NewHandler(websecurity.Middleware(app, cfg, hasSession), &http2.Server{}),
		h2cUpgradeMaxBodyBytes,
	)
}

// maxSecretInputBytes bounds what -add-token=- and -add-token-file read; more
// is an error, never a silent truncation.
const maxSecretInputBytes = 4096

// secretFileReadableByOthers reports whether path is readable by group or
// others, which a file holding a credential should not be.
func secretFileReadableByOthers(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().Perm()&0o044 != 0
}

// resolveAddTokenSpec picks where <host_id>:<token> comes from. A literal
// value on the command line still works (reported as deprecated, because it
// is visible in the process list); "-" reads one line from stdin and a file
// path reads its first line. The secret is never part of an error message.
func resolveAddTokenSpec(value, file string, stdin io.Reader) (spec string, deprecated bool, err error) {
	if value != "" && file != "" {
		return "", false, fmt.Errorf("use only one of -add-token and -add-token-file")
	}
	var r io.Reader
	switch {
	case file != "":
		f, openErr := os.Open(file)
		if openErr != nil {
			return "", false, fmt.Errorf("-add-token-file: %w", openErr)
		}
		defer f.Close()
		r = f
	case value == "-":
		r = stdin
	default:
		return value, true, nil
	}
	data, readErr := io.ReadAll(io.LimitReader(r, maxSecretInputBytes+1))
	if readErr != nil {
		return "", false, fmt.Errorf("reading the token: %w", readErr)
	}
	if len(data) > maxSecretInputBytes {
		return "", false, fmt.Errorf("the token input is longer than %d bytes", maxSecretInputBytes)
	}
	line, _, _ := strings.Cut(string(data), "\n")
	line = strings.TrimRight(line, "\r\n \t")
	if line == "" {
		return "", false, fmt.Errorf("no <host_id>:<token> was provided")
	}
	return line, false, nil
}

// runAddToken registers an ingest token in the persistent SQLite store
// without starting the server.
func runAddToken(dataDir, spec string) error {
	hostID, token, ok := strings.Cut(spec, ":")
	if !ok || hostID == "" || token == "" {
		return fmt.Errorf("invalid -add-token value: want <host_id>:<token>")
	}

	if err := schema.ValidateHostID(hostID); err != nil {
		return fmt.Errorf("invalid -add-token host_id %q: %w", hostID, err)
	}

	store, err := sqlitetokenstore.New(tokenStorePath(dataDir))
	if err != nil {
		return fmt.Errorf("opening token store: %w", err)
	}
	defer store.Close()

	if err := store.AddToken(hostID, token); err != nil {
		return fmt.Errorf("adding token: %w", err)
	}

	fmt.Printf("token added for host %q\n", hostID)
	return nil
}

func tokenStorePath(dataDir string) string {
	return filepath.Join(dataDir, "tokens.db")
}

// Per-agent ingest budget: 20 requests/s sustained with a burst of 100. A
// healthy agent needs 1 request per 15 s (DefaultFlushInterval); a backfill
// after an outage is the worst legitimate case and is already bound by the hub
// verifying one Argon2id per stored credential per request.
const (
	ingestRPS   = 20
	ingestBurst = 100
)

// hub bundles the merged HTTP handler (read API + web UI + /v1/ingest)
// with the stores newHub opened for it, so main and tests can build the
// full wiring once and close it the same way.
type hub struct {
	handler http.Handler
	ingest  *transport.Server
	tokens  *sqlitetokenstore.Store
	devices *hubapi.DeviceTokenStore
	auth    *hubauth.Authenticator
	closers []io.Closer
}

func (h *hub) Close() {
	for _, c := range h.closers {
		if err := c.Close(); err != nil {
			log.Printf("closing store: %v", err)
		}
	}
}

// newHubWithLocalAuth wires the read API and web UI (hubapi.Server) and the
// real /v1/ingest endpoint (transport.Server, per ADR-0008) against storage
// rooted at dataDir, merged into a single handler served by one listener.
// localAuth is required, initialized or not: production passes the configured
// credential paths and tests a private temporary credential, so neither ever
// reads or writes /etc by accident.
func newHubWithLocalAuth(dataDir string, localAuth *hubauth.LocalStore, pipelineConfig ...hubpipeline.Config) (*hub, error) {
	opts := hubOptions{}
	if len(pipelineConfig) > 0 {
		opts.pipeline = pipelineConfig[0]
	}
	return newHubWithOptions(dataDir, localAuth, opts)
}

// hubOptions carries the wiring choices main makes from its flags. The zero
// value is a hub with the default pipeline and no agent kit.
type hubOptions struct {
	pipeline hubpipeline.Config
	// agentKitDir holds the ADR-0032 agent kit. Empty means none: the kit
	// routes answer 404, which is what tests and local builds get.
	agentKitDir string
}

func newHubWithOptions(dataDir string, localAuth *hubauth.LocalStore, opts hubOptions) (*hub, error) {
	if localAuth == nil {
		return nil, fmt.Errorf("configuring human authentication: a local credential store is required")
	}
	relStore, err := storage.NewSQLiteStore(filepath.Join(dataDir, "db"))
	if err != nil {
		return nil, fmt.Errorf("opening relational store: %w", err)
	}

	metricsStore, err := openMetricStoreWithRetry(
		filepath.Join(dataDir, "metrics", string(metricstore.ResolutionRaw)),
		metricstore.DefaultRetention[metricstore.ResolutionRaw],
		metricStoreLockWait, metricStoreLockRetryInterval, metricstore.Open, log.Printf,
	)
	if err != nil {
		relStore.Close()
		return nil, fmt.Errorf("opening metric store: %w", err)
	}

	logStore := logstore.NewStore(filepath.Join(dataDir, "logs"))
	processor, err := hubpipeline.New(relStore, opts.pipeline)
	if err != nil {
		relStore.Close()
		metricsStore.Close()
		return nil, fmt.Errorf("opening log pipeline: %w", err)
	}

	tokenStore, err := sqlitetokenstore.New(tokenStorePath(dataDir))
	if err != nil {
		relStore.Close()
		metricsStore.Close()
		return nil, fmt.Errorf("opening token store: %w", err)
	}

	// Device-token hashes share the SQLite file with ingest credentials, but
	// use their own table and methods because they are never bound to host_id.
	devices := hubapi.NewDeviceTokenStore(tokenStore)
	kit := agentkit.Kit{Dir: opts.agentKitDir}
	readSrv := &hubapi.Server{
		Metrics:     metricsStore,
		Events:      relStore,
		Jobs:        relStore,
		JobPoller:   relStore,
		Logs:        logStore,
		Inventories: relStore,
		// The capability object of each host's latest manifest (ADR-0033).
		Capabilities: relStore,
		WebUI:        webui.FS(),
		Devices:      devices,
		// Same store -add-token writes to: enrolling a host from the web
		// UI (POST /v1/hosts) and from the CLI must produce exactly the
		// same persisted Argon2id hash, not two parallel registries.
		Hosts:       tokenStore,
		HostRecords: relStore,
		// The lifecycle side of that same store: revoking, rotating and
		// listing credentials, and the one-time enrollment codes that let a
		// new machine fetch its own token instead of having it copied by
		// hand (ADR-0008).
		Tokens:      tokenStore,
		Enrollments: tokenStore,
		// Reported in the POST /v1/enrollments response, so the panel never
		// offers an install command this hub cannot serve (ADR-0032).
		AgentKit: kit,
		// Same attribution and rules as the ingest throttle, with its own
		// budget: bad bearer tokens on the device-token routes would
		// otherwise saturate Argon2id and lock people out of the UI.
		ClientAddr: websecurity.ClientThrottleKey,
		// Enrollment budgets a direct client even on a private network, which
		// the failed-authentication throttles above deliberately do not.
		EnrollClientAddr:   websecurity.ClientBudgetKey,
		DeviceAuthFailures: transport.NewFailedAuthLimiter(transport.DefaultFailedAuthBurst, transport.DefaultFailedAuthRefill),
	}

	ingestSrv := &transport.Server{
		Tokens:      tokenStore,
		Idempotency: transport.NewMemoryIdempotencyStore(),
		Receiver: ingestreceiver.New(
			metricsStore,
			relStore,
			logStore,
			ingestreceiver.WithLogProcessor(processor),
			ingestreceiver.WithInventoryUpserter(relStore),
			ingestreceiver.WithHostSeenRecorder(relStore),
			ingestreceiver.WithJobInserter(relStore),
		),
		Manifests: relStore,
		// ADR-0008 asks for a per-token limit. A healthy agent sends one batch
		// every 15 s; after an outage it backfills 200-item batches back to
		// back, bounded by the hub's own Argon2id throughput, so the limit
		// only has to stop a runaway or hostile client, never a catch-up.
		Limiter: transport.NewPerTokenLimiter(ingestRPS, ingestBurst),
		// Failed authentications are throttled per client address as resolved
		// by websecurity: the socket peer, or the nearest hop a configured
		// trusted proxy observed. With no trusted proxies configured, a
		// loopback/private peer is presumed to be a proxy fronting everyone
		// and is not throttled at all (see websecurity.ClientThrottleKey).
		ClientAddr: websecurity.ClientThrottleKey,
		FailedAuth: transport.NewFailedAuthLimiter(transport.DefaultFailedAuthBurst, transport.DefaultFailedAuthRefill),
	}

	// ADR-0019/0023/0025: the human boundary always exists and fails closed.
	// With neither OIDC nor an enabled local credential, the hub serves only
	// the setup screen — never its dashboard to whoever reaches the origin
	// first. Failing to reach a configured issuer stops the hub on purpose,
	// for the same reason.
	authConfig, err := hubauth.ConfigFromEnv()
	if err != nil {
		relStore.Close()
		metricsStore.Close()
		tokenStore.Close()
		return nil, err
	}
	auth, err := hubauth.NewBoundary(context.Background(), authConfig, localAuth)
	if err != nil {
		relStore.Close()
		metricsStore.Close()
		tokenStore.Close()
		return nil, fmt.Errorf("configuring human authentication: %w", err)
	}
	readSrv.Humans = auth
	// ADR-0022 actions need a verified human identity, which only a session
	// provides; in setup mode the boundary withholds the route entirely. The
	// persistent store is also the ingest pull source, so confirmed orders
	// travel only in the established response channel.
	actions := actionconfirm.NewStore(relStore)
	readSrv.Actions = actions
	ingestSrv.Orders = actions

	mux := http.NewServeMux()
	// Registered as an exact path, so it wins over "/" in the ServeMux and
	// the agent-facing ingest never passes through the human boundary:
	// requiring a browser session here would silence every agent at once.
	// Every agent route comes from transport.AgentRoutes, the same list the
	// ingest handler serves: mounting them one by one once left /v1/manifest
	// out, and every agent's capability manifest got a 404.
	agentHandler := ingestSrv.Handler()
	for _, path := range transport.AgentRoutes() {
		mux.Handle(path, agentHandler)
	}
	// These exact routes win over /auth/: they are the unguarded, embedded
	// login and setup shells. API endpoints remain owned by the
	// authenticator below.
	mux.Handle("/auth/login", readSrv.LoginHandler())
	mux.Handle("/auth/setup", readSrv.LoginHandler())
	// The shells' own committed assets must be reachable before a session
	// exists. They are embedded files, never third-party URLs.
	mux.Handle("/assets/", http.FileServer(http.FS(webui.FS())))
	mux.Handle("/bitacora-logo.png", http.FileServer(http.FS(webui.FS())))
	// Browsers fetch tab icons and the web app manifest without credentials
	// (and the sign-in page needs them before any session exists), so these
	// exact, non-sensitive files are served without a session. This is an
	// explicit list of exact paths, never a prefix or extension rule: every
	// other route keeps requiring a session (ADR-0019, ADR-0023, ADR-0025).
	publicFiles := http.FileServer(http.FS(webui.FS()))
	for path, contentType := range map[string]string{
		"/favicon.ico":          "image/x-icon",
		"/favicon-32.png":       "image/png",
		"/icon-180.png":         "image/png",
		"/icon-192.png":         "image/png",
		"/icon-512.png":         "image/png",
		"/manifest.webmanifest": "application/manifest+json",
	} {
		mux.Handle("GET "+path, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", contentType)
			w.Header().Set("Cache-Control", "public, max-age=86400")
			publicFiles.ServeHTTP(w, r)
		}))
	}
	// ADR-0032: the agent installer, archive and checksum are public code
	// with no secret in them, served before any session exists and in setup
	// mode alike — the machine running the installer never has a session.
	// Exact paths only, like the icons above; websecurity budgets them per
	// client address. Registered for every method so that the kit handler,
	// which serves only GET and HEAD, answers a wrong method with its own 405
	// instead of the request falling through to the read API.
	kitHandler := kit.Handler()
	for _, path := range agentkit.Routes() {
		mux.Handle(path, kitHandler)
	}
	mux.Handle("/auth/", auth.Handler())
	mux.Handle("/", readSrv.Handler())

	return &hub{
		handler: mux,
		ingest:  ingestSrv,
		tokens:  tokenStore,
		devices: devices,
		auth:    auth,
		closers: []io.Closer{relStore, metricsStore, tokenStore},
	}, nil
}
