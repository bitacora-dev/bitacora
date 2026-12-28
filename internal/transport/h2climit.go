package transport

import (
	"net/http"
	"net/textproto"

	"golang.org/x/net/http/httpguts"
)

// LimitH2CUpgradeBody bounds the pre-authentication body read that
// golang.org/x/net/http2/h2c performs. For a request carrying the h2c upgrade
// headers (RFC 7540 section 3.2) h2c reads the whole body into memory before
// the wrapped handler, and therefore any authentication, runs. Wrap the
// result of h2c.NewHandler with this so that read is capped at maxBytes; a
// declared Content-Length above it is refused with 413 straight away.
//
// Prior-knowledge h2c (what the agent uses) is not touched: h2c reads only the
// fixed client preface for it, and each HTTP/2 stream then carries its own
// body to the application, which enforces its own caps. Requests that are not
// upgrades pass through unchanged.
func LimitH2CUpgradeBody(next http.Handler, maxBytes int64) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isH2CUpgradeRequest(r.Header) {
			if r.ContentLength > maxBytes {
				http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
		}
		next.ServeHTTP(w, r)
	})
}

// isH2CUpgradeRequest mirrors the check h2c itself applies, so exactly the
// requests h2c would buffer are the ones capped here.
func isH2CUpgradeRequest(h http.Header) bool {
	return httpguts.HeaderValuesContainsToken(h[textproto.CanonicalMIMEHeaderKey("Upgrade")], "h2c") &&
		httpguts.HeaderValuesContainsToken(h[textproto.CanonicalMIMEHeaderKey("Connection")], "HTTP2-Settings")
}
