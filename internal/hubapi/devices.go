package hubapi

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/bitacora-dev/bitacora/internal/transport"
)

// maxDeviceLabelRunes bounds the label a claiming browser supplies.
const maxDeviceLabelRunes = 64

// requireHumanSession answers 401 and reports false unless the request
// carries a signed-in person. A hub with no human boundary configured has no
// way to prove anyone, so it refuses too: the hub binary never runs that way
// (ADR-0025 wires a fail-closed boundary), and failClosed already withholds
// these routes while setup is required.
func (s *Server) requireHumanSession(w http.ResponseWriter, r *http.Request) bool {
	if s.Humans != nil {
		if _, ok := s.Humans.Identity(r); ok {
			return true
		}
	}
	writeJSONError(w, http.StatusUnauthorized, "sign-in required")
	return false
}

// requireDeviceAdmin additionally demands operate on every host. A device
// token reads every host and ignores ADR-0023 scope, so minting, listing or
// revoking one is an installation-wide act, not a per-host one.
func (s *Server) requireDeviceAdmin(w http.ResponseWriter, r *http.Request) bool {
	if !s.requireHumanSession(w, r) {
		return false
	}
	if !s.hostAccessFor(r).scope.AllHosts.Operate {
		writeJSONError(w, http.StatusForbidden, "managing devices requires operate permission on every host")
		return false
	}
	return true
}

// handleDevicePair implements POST /v1/devices/pair: a signed-in person mints
// a short-lived, single-use pairing code for the QR flow (ADR-0014). There is
// no anonymous path, including on a hub that has no device yet.
func (s *Server) handleDevicePair(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireDeviceAdmin(w, r) {
		return
	}
	if s.Devices == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device pairing is not configured")
		return
	}

	code, expiresAt, err := s.Devices.Start(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "starting pairing")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{
		"code":       code,
		"expires_at": expiresAt.Format(time.RFC3339),
		"pair_path":  "/?pair=" + code,
	})
}

// handleDeviceClaim implements POST /v1/devices/claim: exchanges a pairing
// code for the device token (ADR-0014). The claiming browser reaches it
// through the SPA, which sits behind the login redirect, so it holds a
// session by then; the code stays the proof that a signed-in person meant to
// pair this particular device.
func (s *Server) handleDeviceClaim(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.requireHumanSession(w, r) {
		return
	}
	// The token this returns reads every host and ignores ADR-0023 scope, so
	// the claimant must be able to read every host. Refusing before the code
	// is looked up leaves the pairing claimable by someone who can.
	if !s.hostAccessFor(r).scope.SeesEveryHost() {
		writeJSONError(w, http.StatusForbidden, "claiming a device requires read access to every host")
		return
	}
	if s.Devices == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device pairing is not configured")
		return
	}

	var body struct {
		Code  string `json:"code"`
		Label string `json:"label"`
	}
	if !decodeJSONBody(w, r, &body, false) {
		return
	}

	token, ok, err := s.Devices.Claim(r.Context(), body.Code, cleanDeviceLabel(body.Label))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "storing device token")
		return
	}
	if !ok {
		writeJSONError(w, http.StatusNotFound, "pairing code not found, expired, or already claimed")
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"token": token})
}

func cleanDeviceLabel(label string) string {
	if utf8.RuneCountInString(label) > maxDeviceLabelRunes {
		label = string([]rune(label)[:maxDeviceLabelRunes])
	}
	return label
}

// DeviceListEntry is one row of GET /v1/devices. It never carries token
// material: the hub keeps only an Argon2id hash.
type DeviceListEntry = transport.DeviceTokenInfo

// handleListDevices implements GET /v1/devices: the active device tokens.
func (s *Server) handleListDevices(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.requireDeviceAdmin(w, r) {
		return
	}
	if s.Devices == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device pairing is not configured")
		return
	}
	devices, err := s.Devices.List(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "listing devices")
		return
	}
	if devices == nil {
		devices = []DeviceListEntry{}
	}
	writeJSON(w, http.StatusOK, devices)
}

// handleRevokeDevice implements POST /v1/devices/{id}/revoke. The token stops
// authenticating on the next request: lookups read the store every time.
func (s *Server) handleRevokeDevice(w http.ResponseWriter, r *http.Request) {
	if !s.requireDeviceAdmin(w, r) {
		return
	}
	if s.Devices == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "device pairing is not configured")
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeJSONError(w, http.StatusBadRequest, "invalid device id")
		return
	}
	revoked, err := s.Devices.Revoke(r.Context(), id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "revoking device")
		return
	}
	if !revoked {
		writeJSONError(w, http.StatusNotFound, "device not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "revoked": true})
}
