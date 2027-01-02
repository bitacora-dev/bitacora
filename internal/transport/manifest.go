package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"time"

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

type manifestRequest struct {
	HostID       string          `json:"host_id"`
	Hostname     string          `json:"hostname"`
	AgentVersion string          `json:"agent_version"`
	Capabilities json.RawMessage `json:"capabilities"`
}

// capabilityObject returns the manifest's capability object, or nil when
// it is absent or not a JSON object (an agent too old to send one, or a
// malformed one: neither is stored, so the previous copy stays).
func (m manifestRequest) capabilityObject() []byte {
	raw := bytes.TrimSpace(m.Capabilities)
	if len(raw) == 0 || raw[0] != '{' {
		return nil
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		return nil
	}
	return raw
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
	var manifest manifestRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBytes)).Decode(&manifest); err != nil {
		http.Error(w, "invalid manifest", http.StatusBadRequest)
		return
	}
	if manifest.HostID == "" || manifest.Hostname == "" || manifest.AgentVersion == "" {
		http.Error(w, "host_id, hostname and agent_version are required", http.StatusBadRequest)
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
		if caps := manifest.capabilityObject(); caps != nil {
			if err := recorder.RecordHostCapabilities(r.Context(), hostID, caps); err != nil {
				http.Error(w, "storing manifest", http.StatusInternalServerError)
				return
			}
		}
	}
	w.WriteHeader(http.StatusNoContent)
}
