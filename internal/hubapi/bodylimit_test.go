package hubapi

import (
	"net/http"
	"strings"
	"testing"
)

// oversizedJSON is far above any legitimate request to these endpoints (a
// pairing code, an enrollment code or a host id) but small enough to keep the
// test cheap. Without a cap the handlers happily buffer and decode it.
func oversizedJSON(field string) string {
	return `{"` + field + `":"` + strings.Repeat("a", 1<<20) + `"}`
}

func TestJSONBodiesAreCappedBeforeDecoding(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	cases := []struct {
		name, path, bearer, body string
	}{
		{"device claim", "/v1/devices/claim", asOperator, oversizedJSON("code")},
		{"redeem enrollment", "/v1/enroll", "", oversizedJSON("code")},
		{"create host, unauthenticated", "/v1/hosts", "", oversizedJSON("host_id")},
		{"create host, authorized", "/v1/hosts", asOperator, oversizedJSON("host_id")},
		{"create enrollment, unauthenticated", "/v1/enrollments", "", oversizedJSON("host_id")},
		{"create enrollment, authorized", "/v1/enrollments", asOperator, oversizedJSON("host_id")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := post(t, srv, tc.path, tc.bearer, tc.body)
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want %d: %s", rec.Code, http.StatusRequestEntityTooLarge, rec.Body.String())
			}
		})
	}
}

func TestJSONBodyCapDoesNotRejectLegitimateRequests(t *testing.T) {
	srv, _, _, _ := newEnrollmentServer(t)
	if rec := post(t, srv, "/v1/enrollments", asOperator, `{"name":"web-1"}`); rec.Code != http.StatusCreated && rec.Code != http.StatusOK {
		t.Fatalf("legitimate enrollment request status = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := post(t, srv, "/v1/enrollments", asOperator, ""); rec.Code == http.StatusRequestEntityTooLarge || rec.Code == http.StatusBadRequest {
		t.Fatalf("empty body must stay valid, status = %d", rec.Code)
	}
}
