package hubapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/bitacora-dev/bitacora/internal/schema"
)

// maxVisibilityUnitLength bounds the unit name accepted by the override API.
// systemd unit names are at most 255 bytes, so 256 rejects nothing real.
const maxVisibilityUnitLength = 256

// unitVisibilityStore persists the per-host, per-unit visibility override of
// ADR-0031. A missing row means "use the default for the unit's origin".
type unitVisibilityStore interface {
	UnitVisibility(context.Context, string) (map[string]bool, error)
	SetUnitVisibility(context.Context, string, string, bool) error
	ClearUnitVisibility(context.Context, string, string) error
}

// handleUnitVisibility implements PUT and DELETE
// /v1/unit-visibility?host_id=...&unit=... (ADR-0031). PUT takes
// {"visible": true|false} and stores the override; DELETE clears it. Only a
// unit present in the host's current systemd inventory is accepted, so an
// operator cannot create rows for arbitrary names.
func (s *Server) handleUnitVisibility(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPut && r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	host, unit := r.URL.Query().Get("host_id"), r.URL.Query().Get("unit")
	if host == "" || (r.Method != http.MethodGet && (unit == "" || len(unit) > maxVisibilityUnitLength || (!strings.HasSuffix(unit, ".timer") && !strings.HasSuffix(unit, ".service")))) {
		http.Error(w, "host_id and a timer or service unit are required", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodGet {
		if !s.authorizeUnitVisibilityRead(w, r, host) {
			return
		}
	} else if !s.authorizeHostMutation(w, r, host) {
		return
	}
	store, ok := s.Inventories.(unitVisibilityStore)
	if !ok {
		http.Error(w, "unit visibility is not configured", http.StatusServiceUnavailable)
		return
	}
	if r.Method == http.MethodGet {
		overrides, err := store.UnitVisibility(r.Context(), host)
		if err != nil {
			http.Error(w, "reading visibility", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(overrides)
		return
	}
	known, err := s.systemdUnitKnown(r, host, unit)
	if err != nil {
		http.Error(w, "reading systemd inventory", http.StatusInternalServerError)
		return
	}
	if !known {
		http.Error(w, "unit not in the host's systemd inventory", http.StatusNotFound)
		return
	}
	if r.Method == http.MethodDelete {
		err = store.ClearUnitVisibility(r.Context(), host, unit)
	} else {
		var body struct {
			Visible *bool `json:"visible"`
		}
		if json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body) != nil || body.Visible == nil {
			http.Error(w, "visible is required", http.StatusBadRequest)
			return
		}
		err = store.SetUnitVisibility(r.Context(), host, unit, *body.Visible)
	}
	if err != nil {
		http.Error(w, "saving visibility", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) systemdUnitKnown(r *http.Request, host, unit string) (bool, error) {
	kind := schema.InventorySystemdService
	if strings.HasSuffix(unit, ".timer") {
		kind = schema.InventorySystemdTimer
	}
	inv, ok, err := s.Inventories.GetInventory(r.Context(), host, kind)
	if err != nil || !ok {
		return false, err
	}
	for _, item := range inv.Items {
		if item.ID == unit {
			return true, nil
		}
	}
	return false, nil
}

// authorizeUnitVisibilityRead guards the read side of the override API. It
// keeps accepting a device token — reading is what device tokens are for —
// where PUT and DELETE need a session.
func (s *Server) authorizeUnitVisibilityRead(w http.ResponseWriter, r *http.Request, host string) bool {
	if s.Humans != nil {
		if _, ok := s.Humans.Identity(r); ok {
			return !s.hostOutOfOperateScope(w, r, host)
		}
	}
	if s.Devices == nil {
		return true
	}
	token, ok := bearerToken(r)
	if !ok {
		writeJSONError(w, http.StatusUnauthorized, "missing bearer token")
		return false
	}
	valid, err, handled := s.lookupDeviceToken(w, r, token)
	if handled {
		return false
	}
	if err != nil || !valid {
		writeJSONError(w, http.StatusUnauthorized, "invalid device token")
		return false
	}
	return true
}
