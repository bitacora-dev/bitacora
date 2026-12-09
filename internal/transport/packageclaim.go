package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

var ErrPackageClaimRejected = errors.New("package claim rejected")

type orderClaimer interface {
	ClaimPendingOrder(context.Context, string, string) (bool, error)
}

func (s *Server) handlePackageClaim(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	token, ok := bearerToken(r)
	if !ok {
		http.Error(w, "missing bearer token", http.StatusUnauthorized)
		return
	}
	host, ok, err := s.Tokens.Lookup(r.Context(), token)
	if err != nil {
		http.Error(w, "auth error", http.StatusInternalServerError)
		return
	}
	if !ok {
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	var input struct {
		RequestID string `json:"request_id"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&input); err != nil || input.RequestID == "" {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	claimer, ok := s.Orders.(orderClaimer)
	if !ok {
		http.Error(w, "claim unavailable", http.StatusServiceUnavailable)
		return
	}
	claimed, err := claimer.ClaimPendingOrder(r.Context(), host, input.RequestID)
	if err != nil {
		http.Error(w, "claim failed", http.StatusInternalServerError)
		return
	}
	if !claimed {
		http.Error(w, "order expired or already claimed", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *Client) ClaimPackageOrder(ctx context.Context, requestID string) error {
	if err := ValidateTransportSecurity(c.BaseURL); err != nil {
		return err
	}
	payload, err := json.Marshal(struct {
		RequestID string `json:"request_id"`
	}{requestID})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.BaseURL, "/")+"/v1/package-claim", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusConflict {
		return ErrPackageClaimRejected
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("claim failed: %s", resp.Status)
	}
	return nil
}
