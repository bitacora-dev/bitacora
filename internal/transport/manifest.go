package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// HostManifestRecorder persists the identity fields that the hub needs to
// list agents. The capability payload remains agent-owned; this endpoint only
// records the host metadata used by the host selector.
type HostManifestRecorder interface {
	RecordHostManifest(ctx context.Context, hostID, hostname, agentVersion string, receivedAt time.Time) error
}

// HostCapabilitiesRecorder is optionally implemented by the
// HostManifestRecorder: it keeps the manifest's capability object so the
// read API can tell a capability the agent never declared from one it
// declared unavailable, with its reason (ADR-0033 section 5).
type HostCapabilitiesRecorder interface {
	RecordHostCapabilities(ctx context.Context, hostID string, capabilities []byte) error
}

// Bounds on what an agent can store through its manifest. hostname and
// agent_version are served to every panel load (GET /v1/hosts, /v1/fleet)
// and the capability object is read back by the CPU consumers panel
// (ADR-0033), so none of them is kept as sent without a limit.
const (
	// MaxManifestHostnameBytes is the longest DNS name (RFC 1035); a Linux
	// nodename is at most 64 bytes.
	MaxManifestHostnameBytes = 253
	// MaxManifestAgentVersionBytes fits any semantic version with
	// pre-release and build metadata the release process produces.
	MaxManifestAgentVersionBytes = 64
	// MaxManifestCapabilities is the most entries the capability object may
	// carry: the agent declares 27 today (internal/capabilities.All).
	MaxManifestCapabilities = 64
	// MaxManifestCapabilitiesBytes bounds the stored capability object. A
	// full manifest is about 3 KiB; this leaves room for long details.
	MaxManifestCapabilitiesBytes = 32 << 10
)

type manifestRequest struct {
	HostID       string          `json:"host_id"`
	Hostname     string          `json:"hostname"`
	AgentVersion string          `json:"agent_version"`
	Capabilities json.RawMessage `json:"capabilities"`
}

// capabilityObject returns the manifest's capability object, or nil when
// it is absent or not a JSON object (an agent too old to send one, or a
// malformed one: neither is stored, so the previous copy stays). ok is
// false when the object is over MaxManifestCapabilitiesBytes or
// MaxManifestCapabilities entries: the whole manifest is refused then.
// Entries are counted as sent, so a key repeated many times counts each
// time even though it decodes into one map entry.
func (m manifestRequest) capabilityObject() (raw []byte, ok bool) {
	raw = bytes.TrimSpace(m.Capabilities)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, true
	}
	if len(raw) > MaxManifestCapabilitiesBytes {
		return nil, false
	}
	if !json.Valid(raw) {
		return nil, true
	}
	if countObjectEntries(raw, MaxManifestCapabilities) > MaxManifestCapabilities {
		return nil, false
	}
	return raw, true
}

// countObjectEntries counts the members of the JSON object raw, duplicate
// keys included, and stops once it passes limit. raw must be valid JSON
// whose first byte is '{'.
func countObjectEntries(raw []byte, limit int) int {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		return 0
	}
	n := 0
	for dec.More() && n <= limit {
		if _, err := dec.Token(); err != nil {
			return n
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return n
		}
		n++
	}
	return n
}

// validManifestText reports whether s is a value the hub may store and
// serve as a host label: at most maxBytes of valid UTF-8 that renders as
// visible text. It refuses:
//   - a value that is empty after trimming Unicode white space, so no agent
//     can make the panel show a blank label;
//   - control characters (C0, C1, DEL), line and paragraph separators and
//     format characters (bidirectional overrides and isolates, zero-width
//     characters, byte order mark, soft hyphen: Unicode category Cf);
//   - every space separator (Zs) except the plain ASCII space: one ASCII
//     space between visible characters stays allowed in hostname and
//     agent_version, a no-break, em or ideographic space does not;
//   - private use (Co) and unassigned code points (Cn, which includes the
//     noncharacters such as U+FFFE), whose rendering depends on the font;
//   - the letters that render blank (see blankLetters);
//   - U+FFFD, which is what encoding/json turns an unpaired surrogate
//     escape into.
//
// Cn is judged against the Unicode version of the Go release that built the
// hub: a character assigned in a later version is refused until the hub is
// rebuilt with a Go release that knows it.
func validManifestText(s string, maxBytes int) bool {
	if len(s) > maxBytes || !utf8.ValidString(s) {
		return false
	}
	if strings.TrimFunc(s, unicode.IsSpace) == "" {
		return false
	}
	for _, r := range s {
		switch {
		case r == utf8.RuneError, unicode.IsControl(r), blankLetters[r]:
			return false
		case r != ' ' && unicode.Is(unicode.Zs, r):
			return false
		case unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp, unicode.Co):
			return false
		case !unicode.In(r, assignedCategories...):
			return false
		}
	}
	return true
}

// blankLetters are code points Unicode classifies as letters or symbols
// that fonts draw as empty space: the Hangul fillers and the braille blank.
var blankLetters = map[rune]bool{
	'\u115f': true, // HANGUL CHOSEONG FILLER
	'\u1160': true, // HANGUL JUNGSEONG FILLER
	'\u2800': true, // BRAILLE PATTERN BLANK
	'\u3164': true, // HANGUL FILLER
	'\uffa0': true, // HALFWIDTH HANGUL FILLER
}

// assignedCategories are every general category but Cn, so a rune outside
// all of them is unassigned. The C subcategories are listed one by one:
// unicode.C itself also covers unassigned code points.
var assignedCategories = []*unicode.RangeTable{
	unicode.L, unicode.M, unicode.N, unicode.P, unicode.S, unicode.Z,
	unicode.Cc, unicode.Cf, unicode.Co, unicode.Cs,
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.Manifests == nil {
		http.Error(w, "manifest storage is not configured", http.StatusServiceUnavailable)
		return
	}

	hostID, ok := s.authenticate(w, r)
	if !ok {
		return
	}
	// The same checks, in the same order, as /v1/ingest: a token bound to an
	// id the hub refuses elsewhere cannot record a host, and the per-token
	// limiter covers every write an agent token can make.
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
	// Read the whole body first, as /v1/ingest does, so an oversized one
	// gets the same 413 and invalid UTF-8 is seen before encoding/json
	// silently replaces it with U+FFFD.
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		http.Error(w, "reading body", http.StatusBadRequest)
		return
	}
	if int64(len(body)) > maxBytes {
		http.Error(w, "manifest too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !utf8.Valid(body) {
		http.Error(w, "invalid manifest", http.StatusBadRequest)
		return
	}
	var manifest manifestRequest
	if err := json.Unmarshal(body, &manifest); err != nil {
		http.Error(w, "invalid manifest", http.StatusBadRequest)
		return
	}
	if manifest.HostID == "" || manifest.Hostname == "" || manifest.AgentVersion == "" {
		http.Error(w, "host_id, hostname and agent_version are required", http.StatusBadRequest)
		return
	}
	// Fixed texts only: nothing the agent sent is echoed or logged.
	if !validManifestText(manifest.Hostname, MaxManifestHostnameBytes) {
		http.Error(w, "invalid hostname", http.StatusBadRequest)
		return
	}
	if !validManifestText(manifest.AgentVersion, MaxManifestAgentVersionBytes) {
		http.Error(w, "invalid agent_version", http.StatusBadRequest)
		return
	}
	caps, ok := manifest.capabilityObject()
	if !ok {
		http.Error(w, "capabilities exceed the hub's limits", http.StatusBadRequest)
		return
	}
	if manifest.HostID != hostID {
		http.Error(w, "manifest host_id does not match token", http.StatusForbidden)
		return
	}
	if err := s.Manifests.RecordHostManifest(r.Context(), hostID, manifest.Hostname, manifest.AgentVersion, time.Now().UTC()); err != nil {
		http.Error(w, "storing manifest", http.StatusInternalServerError)
		return
	}
	if recorder, ok := s.Manifests.(HostCapabilitiesRecorder); ok {
		if caps != nil {
			if err := recorder.RecordHostCapabilities(r.Context(), hostID, caps); err != nil {
				http.Error(w, "storing manifest", http.StatusInternalServerError)
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
