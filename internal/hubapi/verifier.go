package hubapi

import (
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/bitacora-dev/bitacora/internal/transport"
)

// writeVerifierBusy answers a request whose token could not be checked because
// every Argon2id slot was taken (or the request went away). That says nothing
// about the token, so it must not look like a rejection or a server fault.
func writeVerifierBusy(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "1")
	writeJSONError(w, http.StatusServiceUnavailable, "authentication is busy, retry shortly")
}

// verifyContext gives one authentication a single wait budget for Argon2id
// slots, however many stored credentials it has to scan.
func verifyContext(r *http.Request) *http.Request {
	return r.WithContext(transport.WithVerifyWaitBudget(r.Context(), transport.MaxTokenVerificationWait))
}

// lookupDeviceToken checks a presented device token behind the per-address
// failure budget. When handled is true the response has been written (429 or
// 503) and the caller must stop; otherwise valid and err are the store's
// answer and the caller keeps its own wording for them.
//
// One unit of the address's budget is reserved before the Argon2id work and
// given back only when the token verified or the lookup ended before any
// comparison completed (saturated or cancelled first, storage error before
// the scan). Once a comparison has run the unit stays spent, even if the scan
// is then cancelled or saturated, so a client cannot buy verification work for
// free; and parallel requests cannot overshoot the budget.
func (s *Server) lookupDeviceToken(w http.ResponseWriter, r *http.Request, token string) (valid bool, err error, handled bool) {
	var client string
	if s.DeviceAuthFailures != nil && s.ClientAddr != nil {
		client = s.ClientAddr(r)
	}
	if client != "" && !s.DeviceAuthFailures.Reserve(client) {
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(s.DeviceAuthFailures.RetryAfter(client).Seconds())))))
		writeJSONError(w, http.StatusTooManyRequests, "too many failed authentications")
		return false, nil, true
	}
	ctx := verifyContext(r).Context()
	valid, err = s.Devices.Lookup(ctx, token)
	if client != "" && (valid || transport.VerificationsCompleted(ctx) == 0) {
		s.DeviceAuthFailures.Refund(client)
	}
	if transport.AbortsVerification(err) {
		writeVerifierBusy(w)
		return false, err, true
	}
	return valid, err, false
}

// retryAfterSeconds renders a wait as whole seconds, at least one.
func retryAfterSeconds(wait time.Duration) string {
	return strconv.Itoa(max(1, int(math.Ceil(wait.Seconds()))))
}
