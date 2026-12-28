package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// scriptedHub answers /v1/enroll with the next scripted response; the last
// one repeats. It never sees the wall clock.
type scriptedResponse struct {
	status     int
	retryAfter string
	code       string // machine-readable "code" in the JSON error body
	raw        string // when set, sent as an HTML body instead of JSON (a proxy's page)
}

type scriptedHub struct {
	script []scriptedResponse
	calls  int
}

func (h *scriptedHub) start(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Code string `json:"code"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Code != "the-secret-code" {
			t.Errorf("attempt %d presented code %q", h.calls+1, body.Code)
		}
		resp := h.script[min(h.calls, len(h.script)-1)]
		h.calls++
		w.Header().Set("Content-Type", "application/json")
		if resp.raw != "" {
			w.Header().Set("Content-Type", "text/html")
		}
		if resp.retryAfter != "" {
			w.Header().Set("Retry-After", resp.retryAfter)
		}
		w.WriteHeader(resp.status)
		if resp.raw != "" {
			_, _ = w.Write([]byte(resp.raw))
			return
		}
		if resp.status == http.StatusCreated {
			_ = json.NewEncoder(w).Encode(map[string]string{"host_id": "01JBUSY", "token": "tok-from-hub"})
			return
		}
		out := map[string]string{"error": "refused"}
		if resp.code != "" {
			out["code"] = resp.code
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// stubEnrollWaiting replaces the real waiting with a recorder, and removes
// jitter so the waits are exactly what the policy computed.
func stubEnrollWaiting(t *testing.T) *[]time.Duration {
	t.Helper()
	var waits []time.Duration
	origSleep, origJitter := enrollSleep, enrollJitter
	enrollSleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	enrollJitter = func(time.Duration) time.Duration { return 0 }
	t.Cleanup(func() { enrollSleep, enrollJitter = origSleep, origJitter })
	return &waits
}

func runScripted(t *testing.T, script ...scriptedResponse) (hub *scriptedHub, waits *[]time.Duration, err error, stderr string, tokenFile, hostIDPath string) {
	t.Helper()
	waits = stubEnrollWaiting(t)
	hub = &scriptedHub{script: script}
	url := hub.start(t)
	tokenFile, hostIDPath = enrollPaths(t)
	var out, errOut strings.Builder
	err = runEnroll([]string{"-hub", url, "-code", "the-secret-code", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &out, &errOut)
	return hub, waits, err, errOut.String() + out.String(), tokenFile, hostIDPath
}

func TestEnrollRetriesAfterTooManyRequestsHonouringRetryAfter(t *testing.T) {
	hub, waits, err, output, tokenFile, _ := runScripted(t,
		scriptedResponse{status: http.StatusTooManyRequests, retryAfter: "7", code: errEnrollRateLimited},
		scriptedResponse{status: http.StatusCreated})
	if err != nil {
		t.Fatalf("enrolling: %v", err)
	}
	if hub.calls != 2 {
		t.Fatalf("calls = %d, want 2", hub.calls)
	}
	if len(*waits) != 1 || (*waits)[0] != 7*time.Second {
		t.Fatalf("waits = %v, want exactly the 7s the hub asked for", *waits)
	}
	if _, statErr := os.Stat(tokenFile); statErr != nil {
		t.Fatalf("token not written after a successful retry: %v", statErr)
	}
	if strings.Contains(output, "the-secret-code") {
		t.Fatalf("progress output printed the code: %q", output)
	}
	if !strings.Contains(output, "retrying") {
		t.Fatalf("no progress while waiting: %q", output)
	}
}

func TestEnrollRetriesAfterServiceUnavailable(t *testing.T) {
	hub, waits, err, _, _, _ := runScripted(t,
		scriptedResponse{status: http.StatusServiceUnavailable, retryAfter: "1", code: errEnrollVerifierBusy},
		scriptedResponse{status: http.StatusServiceUnavailable, retryAfter: "1", code: errEnrollVerifierBusy},
		scriptedResponse{status: http.StatusCreated})
	if err != nil {
		t.Fatalf("enrolling: %v", err)
	}
	if hub.calls != 3 || len(*waits) != 2 {
		t.Fatalf("calls = %d, waits = %v", hub.calls, *waits)
	}
}

func TestEnrollWithoutRetryAfterBacksOffExponentially(t *testing.T) {
	_, waits, err, _, _, _ := runScripted(t,
		scriptedResponse{status: http.StatusTooManyRequests, code: errEnrollRateLimited},
		scriptedResponse{status: http.StatusTooManyRequests, code: errEnrollRateLimited},
		scriptedResponse{status: http.StatusTooManyRequests, code: errEnrollRateLimited},
		scriptedResponse{status: http.StatusCreated})
	if err != nil {
		t.Fatalf("enrolling: %v", err)
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	if len(*waits) != len(want) {
		t.Fatalf("waits = %v, want %v", *waits, want)
	}
	for i := range want {
		if (*waits)[i] != want[i] {
			t.Fatalf("waits = %v, want %v", *waits, want)
		}
	}
}

func TestEnrollCapsAHugeRetryAfter(t *testing.T) {
	_, waits, _, _, _, _ := runScripted(t,
		scriptedResponse{status: http.StatusServiceUnavailable, retryAfter: "86400", code: errEnrollVerifierBusy},
		scriptedResponse{status: http.StatusCreated})
	if len(*waits) != 1 || (*waits)[0] > enrollMaxRetryAfter || (*waits)[0] <= 0 {
		t.Fatalf("waits = %v, want one wait capped at %v", *waits, enrollMaxRetryAfter)
	}
}

func TestEnrollIgnoresAnUnusableRetryAfter(t *testing.T) {
	for _, header := range []string{"soon", "-5", "0", "Wed, 21 Oct 2015 07:28:00 GMT"} {
		_, waits, err, _, _, _ := runScripted(t,
			scriptedResponse{status: http.StatusTooManyRequests, retryAfter: header, code: errEnrollRateLimited},
			scriptedResponse{status: http.StatusCreated})
		if err != nil || len(*waits) != 1 || (*waits)[0] < time.Second || (*waits)[0] > enrollMaxRetryAfter {
			t.Fatalf("Retry-After %q: err = %v, waits = %v", header, err, *waits)
		}
	}
}

// A hub that stays busy ends in the dedicated status: nothing was enrolled,
// and the code is still valid.
func TestEnrollGivesUpAfterABoundedWaitWithTheBusyStatus(t *testing.T) {
	hub, waits, err, output, tokenFile, hostIDPath := runScripted(t,
		scriptedResponse{status: http.StatusServiceUnavailable, retryAfter: "10", code: errEnrollVerifierBusy})
	if err == nil {
		t.Fatal("a permanently busy hub reported success")
	}
	if got := enrollExitCode(err); got != enrollExitBusy {
		t.Fatalf("exit code = %d, want %d (hub busy)", got, enrollExitBusy)
	}
	var total time.Duration
	for _, w := range *waits {
		total += w
	}
	if total > enrollRetryBudget {
		t.Fatalf("waited %v in total, want at most %v", total, enrollRetryBudget)
	}
	if hub.calls < 3 || hub.calls != len(*waits)+1 {
		t.Fatalf("calls = %d, waits = %v: want several bounded attempts", hub.calls, *waits)
	}
	if _, statErr := os.Stat(tokenFile); statErr == nil {
		t.Fatal("a busy hub left a token file")
	}
	if _, statErr := os.Stat(hostIDPath); statErr == nil {
		t.Fatal("a busy hub left a host_id file")
	}
	if strings.Contains(output+err.Error(), "the-secret-code") {
		t.Fatalf("output printed the code: %q / %v", output, err)
	}
}

func TestEnrollDoesNotRetryAnythingElse(t *testing.T) {
	for name, tc := range map[string]struct {
		resp scriptedResponse
		want int
	}{
		"rejected code":      {scriptedResponse{status: http.StatusUnauthorized}, enrollExitRefused},
		"bad request":        {scriptedResponse{status: http.StatusBadRequest}, enrollExitRefused},
		"host exists":        {scriptedResponse{status: http.StatusConflict, code: errHostAlreadyEnrolled}, enrollExitRefused},
		"server error":       {scriptedResponse{status: http.StatusInternalServerError}, enrollExitUnknown},
		"bad gateway":        {scriptedResponse{status: http.StatusBadGateway}, enrollExitUnknown},
		"gateway timeout":    {scriptedResponse{status: http.StatusGatewayTimeout}, enrollExitUnknown},
		"proxy 503 page":     {scriptedResponse{status: http.StatusServiceUnavailable, retryAfter: "1", raw: "<html>503</html>"}, enrollExitUnknown},
		"proxy 429, no code": {scriptedResponse{status: http.StatusTooManyRequests, retryAfter: "1"}, enrollExitUnknown},
		"unknown code":       {scriptedResponse{status: http.StatusServiceUnavailable, retryAfter: "1", code: "something_else"}, enrollExitUnknown},
		"enrollment not set": {scriptedResponse{status: http.StatusServiceUnavailable, code: "enrollment_not_configured"}, enrollExitRefused},
	} {
		t.Run(name, func(t *testing.T) {
			hub, waits, err, _, _, _ := runScripted(t, tc.resp)
			if hub.calls != 1 || len(*waits) != 0 {
				t.Fatalf("calls = %d, waits = %v, want a single attempt", hub.calls, *waits)
			}
			if got := enrollExitCode(err); got != tc.want {
				t.Fatalf("exit code = %d, want %d", got, tc.want)
			}
		})
	}
}

// An answer that was lost after the hub may have written something is never
// retried: the same code would find itself spent.
func TestEnrollDoesNotRetryAfterANetworkFailure(t *testing.T) {
	waits := stubEnrollWaiting(t)
	tokenFile, hostIDPath := enrollPaths(t)
	var out, errOut strings.Builder
	err := runEnroll([]string{"-hub", "http://127.0.0.1:1", "-code", "c", "-token-file", tokenFile, "-host-id-path", hostIDPath}, strings.NewReader(""), &out, &errOut)
	if enrollExitCode(err) != enrollExitUnknown || len(*waits) != 0 {
		t.Fatalf("exit = %d, waits = %v", enrollExitCode(err), *waits)
	}
}

func TestEnrollBusyStatusIsDistinct(t *testing.T) {
	seen := map[int]string{}
	for name, code := range map[string]int{"refused": enrollExitRefused, "unknown": enrollExitUnknown, "busy": enrollExitBusy, "default": 1} {
		if other, dup := seen[code]; dup {
			t.Fatalf("%s and %s share exit status %d", name, other, code)
		}
		seen[code] = name
	}
	if enrollExitRefused != 3 || enrollExitUnknown != 4 {
		t.Fatal("statuses 3 and 4 keep the meaning install.sh relies on")
	}
}

// A proxy or CDN can emit a 429 or 503 after the hub committed. Such an answer
// is an unknown outcome: no retry, and what it carried is echoed once, bounded
// and without control characters.
func TestEnrollEchoesAForeignBusyPageOnceAndSanitised(t *testing.T) {
	page := "<html>\x1b[31mBad gateway\x07\r\n" + strings.Repeat("x", 5000) + "</html>"
	hub, waits, err, output, _, _ := runScripted(t, scriptedResponse{status: http.StatusServiceUnavailable, retryAfter: "1", raw: page})
	if hub.calls != 1 || len(*waits) != 0 || enrollExitCode(err) != enrollExitUnknown {
		t.Fatalf("calls = %d, waits = %v, exit = %d", hub.calls, *waits, enrollExitCode(err))
	}
	for _, r := range err.Error() + output {
		if r != '\n' && (r < 0x20 || r == 0x7f) {
			t.Fatalf("control character %q echoed: %q", r, err.Error())
		}
	}
	if len(err.Error()) > 1000 {
		t.Fatalf("echoed %d bytes of a foreign page", len(err.Error()))
	}
}

// While retrying, the hub's own answer is not echoed on every attempt.
func TestEnrollProgressDoesNotRepeatTheResponseBody(t *testing.T) {
	_, _, err, output, _, _ := runScripted(t,
		scriptedResponse{status: http.StatusServiceUnavailable, retryAfter: "1", code: errEnrollVerifierBusy},
		scriptedResponse{status: http.StatusServiceUnavailable, retryAfter: "1", code: errEnrollVerifierBusy},
		scriptedResponse{status: http.StatusCreated})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output, "refused") || strings.Contains(output, "{") {
		t.Fatalf("progress echoes the body: %q", output)
	}
}
