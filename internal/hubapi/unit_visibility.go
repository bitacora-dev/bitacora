package hubapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
)

type unitVisibilityStore interface {
	UnitVisibility(context.Context, string) (map[string]bool, error)
	SetUnitVisibility(context.Context, string, string, bool) error
	ClearUnitVisibility(context.Context, string, string) error
}

func (s *Server) handleUnitVisibility(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut && r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	host, unit := r.URL.Query().Get("host_id"), r.URL.Query().Get("unit")
	if host == "" || unit == "" || (!strings.HasSuffix(unit, ".timer") && !strings.HasSuffix(unit, ".service")) {
		http.Error(w, "host_id and a timer or service unit are required", http.StatusBadRequest)
		return
	}
	if !s.authorizeHostMutation(w, r, host) {
		return
	}
	store, ok := s.Inventories.(unitVisibilityStore)
	if !ok {
		http.Error(w, "unit visibility is not configured", http.StatusServiceUnavailable)
		return
	}
	var err error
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
