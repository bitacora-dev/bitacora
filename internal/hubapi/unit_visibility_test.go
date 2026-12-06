package hubapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
	"github.com/bitacora-dev/bitacora/internal/storage"
)

func TestUnitVisibilityRequiresAuthAndPersists(t *testing.T) {
	db, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, _, _, token := newEnrollmentServer(t)
	srv.Inventories = db
	path := "/v1/unit-visibility?host_id=host-a&unit=backup.timer"
	send := func(method, token, body string) int {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if got := send(http.MethodPut, "", `{"visible":true}`); got != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", got)
	}
	if got := send(http.MethodPut, token, `{"visible":true}`); got != http.StatusNoContent {
		t.Fatalf("set: %d", got)
	}
	got, err := db.UnitVisibility(t.Context(), "host-a")
	if err != nil || !got["backup.timer"] {
		t.Fatalf("stored %v %v", got, err)
	}
	if got := send(http.MethodDelete, token, ""); got != http.StatusNoContent {
		t.Fatalf("clear: %d", got)
	}
}

func TestUnitVisibilityRequiresHostOperateScope(t *testing.T) {
	db, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, _, _, _ := newEnrollmentServer(t)
	srv.Inventories = db
	srv.Humans = fakeHumanIdentity{identity: localOperator}
	srv.HostScopes = assignedScopes{localOperator.Subject: {Hosts: map[string]hubauth.HostCapabilities{"host-a": {View: true}}}}
	req := httptest.NewRequest(http.MethodPut, "/v1/unit-visibility?host_id=host-a&unit=backup.timer", strings.NewReader(`{"visible":true}`))
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d", rec.Code)
	}
}
