package transport

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

type claimSource struct {
	host, id string
	claim    bool
}

func (s *claimSource) NextPendingOrder(context.Context, string) *bitacorapb.PendingPackageOperation {
	return nil
}
func (s *claimSource) ClaimPendingOrder(_ context.Context, host, id string) (bool, error) {
	s.host, s.id = host, id
	return s.claim, nil
}
func TestPackageClaimUsesAuthenticatedHost(t *testing.T) {
	tokens := NewMemoryTokenStore()
	if err := tokens.AddToken("host-a", "token-a"); err != nil {
		t.Fatal(err)
	}
	source := &claimSource{claim: true}
	srv := (&Server{Tokens: tokens, Orders: source}).Handler()
	req := httptest.NewRequest(http.MethodPost, "/v1/package-claim", strings.NewReader(`{"request_id":"one"}`))
	req.Header.Set("Authorization", "Bearer token-a")
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || source.host != "host-a" || source.id != "one" {
		t.Fatalf("status=%d host=%s id=%s", rec.Code, source.host, source.id)
	}
	source.claim = false
	req = httptest.NewRequest(http.MethodPost, "/v1/package-claim", strings.NewReader(`{"request_id":"one"}`))
	req.Header.Set("Authorization", "Bearer token-a")
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusConflict {
		t.Fatal(rec.Code)
	}
	req = httptest.NewRequest(http.MethodPost, "/v1/package-claim", strings.NewReader(`{"request_id":"one"}`))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatal(rec.Code)
	}
}
