package agentkit

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func writeKit(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("content of "+name+"\n"), 0o644); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
	return dir
}

func fullKit(t *testing.T) string {
	return writeKit(t, "install.sh", "linux-amd64.tar.gz", "linux-amd64.tar.gz.sha256")
}

func serve(t *testing.T, h http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestKitServesEachFileWithItsLengthAndType(t *testing.T) {
	dir := fullKit(t)
	h := Kit{Dir: dir}.Handler()

	for path, want := range map[string]struct{ name, contentType string }{
		InstallerPath: {"install.sh", "text/plain; charset=utf-8"},
		ArchivePath:   {"linux-amd64.tar.gz", "application/gzip"},
		ChecksumPath:  {"linux-amd64.tar.gz.sha256", "text/plain; charset=utf-8"},
	} {
		rec := serve(t, h, http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d, want 200", path, rec.Code)
		}
		body, _ := io.ReadAll(rec.Body)
		if string(body) != "content of "+want.name+"\n" {
			t.Errorf("GET %s served %q, want the content of %s", path, body, want.name)
		}
		if got := rec.Header().Get("Content-Type"); got != want.contentType {
			t.Errorf("GET %s Content-Type = %q, want %q", path, got, want.contentType)
		}
		if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len(body)) {
			t.Errorf("GET %s Content-Length = %q, want %d", path, got, len(body))
		}
	}
}

func TestKitAnswersHeadWithoutABody(t *testing.T) {
	h := Kit{Dir: fullKit(t)}.Handler()
	rec := serve(t, h, http.MethodHead, ArchivePath)
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("HEAD = %d with %d body bytes, want 200 and no body", rec.Code, rec.Body.Len())
	}
	if rec.Header().Get("Content-Length") == "" {
		t.Fatal("HEAD carries no Content-Length")
	}
}

// ADR-0032: a hub without the artifact answers 404 on all three routes, and
// a partial kit counts as no kit — an installer whose archive is missing
// would only fail later, on the operator's machine.
func TestKitWithAnyFileMissingServesNothing(t *testing.T) {
	cases := map[string]string{
		"no directory configured":  "",
		"directory does not exist": filepath.Join(t.TempDir(), "absent"),
		"empty directory":          t.TempDir(),
		"archive missing":          writeKit(t, "install.sh", "linux-amd64.tar.gz.sha256"),
		"checksum missing":         writeKit(t, "install.sh", "linux-amd64.tar.gz"),
		"installer missing":        writeKit(t, "linux-amd64.tar.gz", "linux-amd64.tar.gz.sha256"),
	}
	for name, dir := range cases {
		t.Run(name, func(t *testing.T) {
			kit := Kit{Dir: dir}
			if kit.Available() {
				t.Fatal("Available() = true, want false")
			}
			for _, path := range Routes() {
				if rec := serve(t, kit.Handler(), http.MethodGet, path); rec.Code != http.StatusNotFound {
					t.Errorf("GET %s = %d, want 404", path, rec.Code)
				}
			}
		})
	}
}

// A directory in place of a file is not a kit file, whatever its name.
func TestKitDoesNotTreatADirectoryAsAFile(t *testing.T) {
	dir := writeKit(t, "install.sh", "linux-amd64.tar.gz.sha256")
	if err := os.Mkdir(filepath.Join(dir, "linux-amd64.tar.gz"), 0o755); err != nil {
		t.Fatal(err)
	}
	if (Kit{Dir: dir}).Available() {
		t.Fatal("Available() = true with a directory as the archive")
	}
}

func TestKitServesOnlyItsThreeExactPaths(t *testing.T) {
	dir := fullKit(t)
	// Something else in the kit directory must never become reachable.
	if err := os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := Kit{Dir: dir}.Handler()
	for _, path := range []string{
		"/v1/agent/", "/v1/agent", "/v1/agent/SHA256SUMS", "/v1/agent/install.sh/",
		"/v1/agent/install.sh/x", "/v1/agent/../agent/install.sh", "/v1/agent/linux-arm64.tar.gz",
	} {
		if rec := serve(t, h, http.MethodGet, path); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", path, rec.Code)
		}
	}
}

func TestKitRefusesWrites(t *testing.T) {
	h := Kit{Dir: fullKit(t)}.Handler()
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := serve(t, h, method, InstallerPath)
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s = %d, want 405", method, rec.Code)
		}
	}
}

func TestKitNoticesFilesRemovedAfterStart(t *testing.T) {
	dir := fullKit(t)
	kit := Kit{Dir: dir}
	if !kit.Available() {
		t.Fatal("full kit not available")
	}
	if err := os.Remove(filepath.Join(dir, "linux-amd64.tar.gz")); err != nil {
		t.Fatal(err)
	}
	if kit.Available() {
		t.Fatal("Available() still true after the archive was removed")
	}
	if rec := serve(t, kit.Handler(), http.MethodGet, InstallerPath); rec.Code != http.StatusNotFound {
		t.Fatalf("GET installer = %d after the archive was removed, want 404", rec.Code)
	}
}
