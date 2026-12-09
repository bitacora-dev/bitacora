package agentactions

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
)

func TestExecutorCapabilityFailsClosed(t *testing.T) {
	for _, tt := range []struct {
		name                              string
		statErr                           error
		unit                              string
		unitErr                           error
		service                           string
		serviceErr                        error
		wantBinary, wantUnit, wantService string
	}{
		{"available", nil, "active", nil, "static", nil, "available", "available", "available"},
		{"service absent", nil, "active", nil, "missing", nil, "available", "available", "unavailable"},
		{"service masked", nil, "active", nil, "masked", nil, "available", "available", "unavailable"},
		{"service unknown", nil, "active", nil, "", errors.New("bus unavailable"), "available", "available", "unknown"},
		{"service unknown state", nil, "active", nil, "surprise", nil, "available", "available", "unknown"},
		{"missing", fs.ErrNotExist, "inactive", nil, "missing", nil, "unavailable", "unavailable", "unavailable"},
		{"unknown", fs.ErrPermission, "", errors.New("bus unavailable"), "", errors.New("bus unavailable"), "unknown", "unknown", "unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := detectExecutor(func(string) error { return tt.statErr }, func() (string, error) { return tt.unit, tt.unitErr }, func() (string, error) { return tt.service, tt.serviceErr })
			if got.Binary != tt.wantBinary || got.PathUnit != tt.wantUnit || got.ServiceUnit != tt.wantService {
				t.Fatalf("got %+v", got)
			}
		})
	}
}

func TestHelperAllowlist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "actions.json")
	if got, _ := HelperAllowlist(path); got != "unavailable" {
		t.Fatalf("missing config = %q", got)
	}
	if err := os.WriteFile(path, []byte(`{"refresh_package_cache":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	state, list := HelperAllowlist(path)
	if state != "available" || !list.RefreshPackageCache || list.ApplyPendingPackageUpdates {
		t.Fatalf("state=%s list=%+v", state, list)
	}
	if err := os.WriteFile(path, []byte(`{`), 0600); err != nil {
		t.Fatal(err)
	}
	if got, _ := HelperAllowlist(path); got != "unknown" {
		t.Fatalf("invalid config = %q", got)
	}
}
