package transport

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/protobuf/proto"

	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

// DefaultMaxBodyBytes caps a single ingest request body. ADR-0008 targets
// ~1 MB batches; this leaves headroom for the pre-decompression, still-
// compressed size and a safety margin, without being unbounded.
const DefaultMaxBodyBytes = 4 << 20

// DefaultMaxDecompressedBytes caps the size a request body may expand to.
//
// Legitimate batches are at most DefaultBackfillBatchSize items and, once
// compressed, at most DefaultMaxBodyBytes; log and metric text compresses
// roughly 10-20x, so 4x the compressed cap (16 MiB) is far above any real
// batch while keeping one request's memory bounded (the decoder's measured
// peak is a small multiple of this, and there is no concurrency limiter).
const DefaultMaxDecompressedBytes = 16 << 20

// BatchReceiver is handed every successfully authenticated, decoded,
// non-duplicate batch. The hub wires this to real storage
// (storage.Relational, metricstore, logstore) — this package doesn't
// assume a specific backend, only the wire protocol and its guarantees.
type BatchReceiver interface {
	ReceiveBatch(ctx context.Context, hostID string, batch *bitacorapb.Batch) error
}

// PendingOrderSource returns the next human-confirmed, unexpired order for a
// host. It deliberately returns the closed protobuf type, not a command or
// argument string.
type PendingOrderSource interface {
	NextPendingOrder(ctx context.Context, hostID string) *bitacorapb.PendingPackageOperation
}

// Server implements POST /v1/ingest (ADR-0008).
type Server struct {
	Tokens       TokenStore
	Idempotency  IdempotencyStore
	Receiver     BatchReceiver
	Orders       PendingOrderSource
	Manifests    HostManifestRecorder
	Limiter      *PerTokenLimiter // nil disables rate limiting
	MaxBodyBytes int64            // 0 = DefaultMaxBodyBytes
	// MaxDecompressedBytes bounds the decompressed batch; 0 = DefaultMaxDecompressedBytes.
	MaxDecompressedBytes int64

	// ClientAddr resolves the address a request should be attributed to for
	// failed-authentication throttling. The hub passes the resolver that only
	// honours forwarding headers from configured trusted proxies; nil, or an
	// empty answer, disables the per-address throttle for that request.
	ClientAddr func(*http.Request) string
	// FailedAuth refuses clients that keep presenting tokens that do not
	// verify, before more Argon2id work is done for them. nil disables it.
	FailedAuth *FailedAuthLimiter
}

// authenticate resolves the bearer token of r to its host_id, writing the
// error response itself when it cannot. It is the single place the ingest
// endpoints verify a token, so the failed-authentication throttle and the
// verification-saturation answer cover all of them.
func (s *Server) authenticate(w http.ResponseWriter, r *http.Request) (string, bool) {
	token, ok := bearerToken(r)
	if !ok {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return "", false
	}

	// One wait budget for the whole authentication: scanning many credentials
	// must not multiply the wait (and the connection it holds) by their number.
	ctx := WithVerifyWaitBudget(r.Context(), MaxTokenVerificationWait)

	var client string
	if s.FailedAuth != nil && s.ClientAddr != nil {
		client = s.ClientAddr(r)
	}
	if client != "" && !s.FailedAuth.Reserve(client) {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(s.FailedAuth.RetryAfter(client).Seconds())))))
		http.Error(w, "too many failed authentications", http.StatusTooManyRequests)
		return "", false
	}

	hostID, ok, err := s.Tokens.Lookup(ctx, token)
	if client != "" && (ok || VerificationsCompleted(ctx) == 0) {
		s.FailedAuth.Refund(client)
	}
	if AbortsVerification(err) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "authentication is busy, retry shortly", http.StatusServiceUnavailable)
		return "", false
	}
	if err != nil {
		http.Error(w, "auth error", http.StatusInternalServerError)
		return "", false
	}
	if !ok {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return "", false
	}
	return hostID, true
}

// The agent-facing paths this Server serves. Agents and the hub binary both
// refer to these constants, so a path cannot be served here yet left
// unmounted by the hub (the manifest route once was, and every agent's
// manifest got a 404 from the read API instead).
const (
	// IngestPath receives telemetry batches (ADR-0008).
	IngestPath = "/v1/ingest"
	// ManifestPath receives the agent's capability manifest (ADR-0004).
	ManifestPath = "/v1/manifest"
	// PackageClaimPath lets an agent claim a confirmed package order (ADR-0022).
	PackageClaimPath = "/v1/package-claim"
)

// AgentRoutes returns every path Handler serves. The hub mounts exactly
// these on its own mux; a route added to Handler and not listed here fails
// TestHandlerServesExactlyAgentRoutes.
func AgentRoutes() []string {
	return []string{IngestPath, ManifestPath, PackageClaimPath}
}

func (s *Server) routes() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		IngestPath:       s.handleIngest,
		ManifestPath:     s.handleManifest,
		PackageClaimPath: s.handlePackageClaim,
	}
}

// Handler returns the http.Handler serving AgentRoutes.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	for path, handler := range s.routes() {
		mux.HandleFunc(path, handler)
	}
	return mux
}

// NewH2CServer returns an *http.Server serving this Server's handler over
// HTTP/2 cleartext (h2c) at addr — the mode used on the loopback/Tailscale
// interface, where TLS is optional (ADR-0008: the network already provides
// confidentiality there).
func (s *Server) NewH2CServer(addr string) *http.Server {
	h2s := &http2.Server{}
	return &http.Server{
		Addr:    addr,
		Handler: LimitH2CUpgradeBody(h2c.NewHandler(s.Handler(), h2s), DefaultMaxBodyBytes),
	}
}

func (s *Server) handleIngest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	hostID, ok := s.authenticate(w, r)
	if !ok {
		return
	}

	// A token bound to an id the hub refuses everywhere else would have every
	// item rejected at validation after the batch was already marked seen.
	// Fail loudly instead of acknowledging data that is then dropped.
	if err := schema.ValidateHostID(hostID); err != nil {
		http.Error(w, "token is bound to an invalid host_id; re-enroll the host", http.StatusForbidden)
		return
	}

	if s.Limiter != nil && !s.Limiter.Allow(hostID) {
		http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
		return
	}

	maxBytes := s.MaxBodyBytes
	if maxBytes == 0 {
		maxBytes = DefaultMaxBodyBytes
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		http.Error(w, "reading body", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > maxBytes {
		http.Error(w, "batch too large", http.StatusRequestEntityTooLarge)
		return
	}

	maxRaw := s.MaxDecompressedBytes
	if maxRaw == 0 {
		maxRaw = DefaultMaxDecompressedBytes
	}
	raw, err := decompressZstd(body, maxRaw)
	if errors.Is(err, errDecompressedTooLarge) {
		http.Error(w, "batch too large once decompressed", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil {
		http.Error(w, "decompressing body", http.StatusBadRequest)
		return
	}

	var batch bitacorapb.Batch
	if err := proto.Unmarshal(raw, &batch); err != nil {
		http.Error(w, "invalid protobuf", http.StatusBadRequest)
		return
	}

	if batch.GetHostId() != hostID {
		// ADR-0008: "el hub rechaza un lote cuyo host_id no coincida con
		// el del token. Un agente comprometido no puede falsificar datos
		// de otra máquina."
		http.Error(w, "batch host_id does not match token", http.StatusForbidden)
		return
	}
	if !itemsBelongToHost(&batch, hostID) {
		http.Error(w, "item host_id does not match token", http.StatusForbidden)
		return
	}
	if batch.GetBatchId() == "" {
		http.Error(w, "batch_id is required", http.StatusBadRequest)
		return
	}

	duplicate, err := s.Idempotency.MarkSeen(r.Context(), hostID, batch.GetBatchId())
	if err != nil {
		http.Error(w, "idempotency check failed", http.StatusInternalServerError)
		return
	}

	if !duplicate {
		if err := s.Receiver.ReceiveBatch(r.Context(), hostID, &batch); err != nil {
			http.Error(w, "storing batch", http.StatusInternalServerError)
			return
		}
	}

	resp := &bitacorapb.IngestResponse{LastOffset: batch.GetBatchId(), Duplicate: duplicate}
	if s.Orders != nil {
		resp.PendingPackageOperation = s.Orders.NextPendingOrder(r.Context(), hostID)
	}
	respBytes, err := proto.Marshal(resp)
	if err != nil {
		http.Error(w, "encoding response", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/x-protobuf")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(respBytes)
}

func bearerToken(r *http.Request) (string, bool) {
	h := r.Header.Get("Authorization")
	const prefix = "Bearer "
	if !strings.HasPrefix(h, prefix) {
		return "", false
	}
	return strings.TrimPrefix(h, prefix), true
}

// itemsBelongToHost reports whether every item in the batch is attributed to
// hostID. An empty item host_id means "the authenticated host" (the receiver
// fills it in); any other value is an attempt to write on behalf of another
// host with this host's token.
func itemsBelongToHost(batch *bitacorapb.Batch, hostID string) bool {
	ok := func(id string) bool { return id == "" || id == hostID }
	for _, m := range batch.GetMetrics() {
		if !ok(m.GetHostId()) {
			return false
		}
	}
	for _, e := range batch.GetEvents() {
		if !ok(e.GetHostId()) {
			return false
		}
	}
	for _, l := range batch.GetLogLines() {
		if !ok(l.GetHostId()) {
			return false
		}
	}
	for _, i := range batch.GetInventories() {
		if !ok(i.GetHostId()) {
			return false
		}
	}
	for _, j := range batch.GetJobs() {
		if !ok(j.GetHostId()) {
			return false
		}
	}
	return true
}
