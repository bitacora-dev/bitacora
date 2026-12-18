package transport

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A chunked upgrade request declares no length, so the cap has to hold while
// the body is read, not only on the header. The inner handler stands in for
// h2c, which reads the whole body with io.ReadAll before anything else runs.
func TestLimitH2CUpgradeBodyBoundsAChunkedBodyWhileReading(t *testing.T) {
	const limit = 1024
	var read int
	var readErr error
	h := LimitH2CUpgradeBody(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		read, readErr = len(body), err
	}), limit)

	req := httptest.NewRequest(http.MethodPost, "/v1/ingest", io.NopCloser(strings.NewReader(strings.Repeat("a", 1<<20))))
	req.ContentLength = -1 // chunked
	req.Header.Set("Connection", "Upgrade, HTTP2-Settings")
	req.Header.Set("Upgrade", "h2c")
	req.Header.Set("HTTP2-Settings", "AAMAAABkAAQAoAAAAAIAAAAA")
	h.ServeHTTP(httptest.NewRecorder(), req)

	var tooLarge *http.MaxBytesError
	if !errors.As(readErr, &tooLarge) {
		t.Fatalf("read error = %v, want *http.MaxBytesError", readErr)
	}
	if read > limit {
		t.Fatalf("handler read %d bytes past a cap of %d", read, limit)
	}
}

func TestLimitH2CUpgradeBodyLeavesOtherRequestsAlone(t *testing.T) {
	var read int
	h := LimitH2CUpgradeBody(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		read = len(body)
	}), 16)
	req := httptest.NewRequest(http.MethodPost, "/v1/ingest", strings.NewReader(strings.Repeat("a", 1000)))
	h.ServeHTTP(httptest.NewRecorder(), req)
	if read != 1000 {
		t.Fatalf("a non-upgrade request body was cut to %d bytes", read)
	}
}
