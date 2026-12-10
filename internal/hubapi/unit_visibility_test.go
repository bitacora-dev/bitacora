package hubapi

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
	"github.com/bitacora-dev/bitacora/internal/schema"
	"github.com/bitacora-dev/bitacora/internal/storage"
)

// seedSystemdTimer stores a systemd timer inventory holding backup.timer for
// host-a, so the override API accepts that unit.
func seedSystemdTimer(t *testing.T, db *storage.SQLiteStore) {
	t.Helper()
	inv := schema.Inventory{HostID: "host-a", Kind: schema.InventorySystemdTimer, ReportedAt: time.Now().UTC(), Schema: 1,
		Items: []schema.InventoryItem{{ID: "backup.timer", Name: "backup.timer", Attrs: schema.Labels{"unit": "backup.service", "origin": "vendor"}}}}
	if err := db.UpsertInventory(t.Context(), inv); err != nil {
		t.Fatal(err)
	}
}

func TestUnitVisibilityRequiresAuthAndPersists(t *testing.T) {
	db, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seedSystemdTimer(t, db)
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
	got, err = db.UnitVisibility(t.Context(), "host-a")
	if err != nil || len(got) != 0 {
		t.Fatalf("after clear %v %v", got, err)
	}
}

func TestUnitVisibilityRejectsInvalidAndUnknownUnits(t *testing.T) {
	db, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seedSystemdTimer(t, db)
	srv, _, _, token := newEnrollmentServer(t)
	srv.Inventories = db
	long := strings.Repeat("a", maxVisibilityUnitLength) + ".timer"
	tests := []struct {
		name, method, unit, body string
		want                     int
	}{
		{"too long put", http.MethodPut, long, `{"visible":true}`, http.StatusBadRequest},
		{"too long delete", http.MethodDelete, long, "", http.StatusBadRequest},
		{"not a timer or service", http.MethodPut, "backup.socket", `{"visible":true}`, http.StatusBadRequest},
		{"missing visible", http.MethodPut, "backup.timer", `{}`, http.StatusBadRequest},
		{"unknown timer put", http.MethodPut, "other.timer", `{"visible":true}`, http.StatusNotFound},
		{"unknown timer delete", http.MethodDelete, "other.timer", "", http.StatusNotFound},
		{"service without inventory", http.MethodPut, "backup.service", `{"visible":true}`, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, "/v1/unit-visibility?host_id=host-a&unit="+tt.unit, strings.NewReader(tt.body))
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != tt.want {
				t.Fatalf("status %d, want %d: %s", rec.Code, tt.want, rec.Body)
			}
		})
	}
	got, err := db.UnitVisibility(t.Context(), "host-a")
	if err != nil || len(got) != 0 {
		t.Fatalf("rejected requests stored rows: %v %v", got, err)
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

func TestUnitVisibilityReadsOverridesWithHostScope(t *testing.T) {
	db, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seedSystemdTimer(t, db)
	if err := db.SetUnitVisibility(t.Context(), "host-a", "backup.timer", true); err != nil {
		t.Fatal(err)
	}
	srv, _, _, token := newEnrollmentServer(t)
	srv.Inventories = db
	request := func(bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v1/unit-visibility?host_id=host-a", nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		return rec
	}
	if rec := request(""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated: %d", rec.Code)
	}
	rec := request(token)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"backup.timer":true`) {
		t.Fatalf("read: %d %s", rec.Code, rec.Body)
	}
	srv.Humans = fakeHumanIdentity{identity: localOperator}
	srv.HostScopes = assignedScopes{localOperator.Subject: {Hosts: map[string]hubauth.HostCapabilities{"host-a": {View: true}}}}
	if rec := request(""); rec.Code != http.StatusNotFound {
		t.Fatalf("outside mutation scope: %d", rec.Code)
	}
}
