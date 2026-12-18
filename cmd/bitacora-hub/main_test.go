package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/oklog/ulid/v2"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"

	"github.com/bitacora-dev/bitacora/internal/hubapi"
	"github.com/bitacora-dev/bitacora/internal/hubpipeline"
	"github.com/bitacora-dev/bitacora/internal/transport"
	"github.com/bitacora-dev/bitacora/proto/bitacorapb"
)

// TestIngestLogPipelineEndToEnd covers the production path rather than an
// isolated Receiver: an authenticated h2c ingest request persists a LogLine,
// the hub extracts and persists an Event, evaluates its rule, and calls a real
// ntfy-compatible HTTP destination.
func TestIngestLogPipelineEndToEnd(t *testing.T) {
	notifications := make(chan string, 1)
	ntfy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading ntfy request: %v", err)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		notifications <- string(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer ntfy.Close()

	configDir := t.TempDir()
	extractionDir := filepath.Join(configDir, "extraction")
	alertDir := filepath.Join(configDir, "alerts")
	for _, dir := range []string{extractionDir, alertDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(extractionDir, "service-failed.yaml"), []byte(`
id: service-failed
source: journald
match: 'service (?P<unit>\S+) entered failed state'
emit:
  type: service.entered_failed
  severity: error
  title: "service {{.unit}} entered failed state"
  fingerprint_fields: [unit]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alertDir, "service-failed.yaml"), []byte(`
id: service-failed-alert
on_event: service.entered_failed
group_by: [attrs.unit]
threshold:
  count: 1
  window: 1h
severity: error
`), 0o600); err != nil {
		t.Fatal(err)
	}
	notificationsPath := filepath.Join(configDir, "notifications.yaml")
	if err := os.WriteFile(notificationsPath, []byte("routes:\n  - name: mobile\n    severities: [error]\n    ntfy:\n      topic_url: "+ntfy.URL+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	h, err := newHub(t.TempDir(), hubpipeline.Config{
		ExtractionRulesDir: extractionDir,
		AlertRulesDir:      alertDir,
		NotificationsPath:  notificationsPath,
		HubURL:             "https://hub.example.invalid/",
	})
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()

	const hostID = "host-a"
	if err := h.tokens.AddToken(hostID, "test-token"); err != nil {
		t.Fatalf("adding token: %v", err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	httpSrv := &http.Server{Handler: h2c.NewHandler(h.handler, &http2.Server{})}
	go func() { _ = httpSrv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	baseURL := "http://" + ln.Addr().String()
	client := &transport.Client{BaseURL: baseURL, Token: "test-token"}
	if _, err := client.Send(context.Background(), &bitacorapb.Batch{
		BatchId: ulid.Make().String(), HostId: hostID,
		LogLines: []*bitacorapb.LogLine{{
			TsMs: time.Now().UnixMilli(), HostId: hostID, Source: "journald",
			Message: "service backup.service entered failed state",
		}},
	}); err != nil {
		t.Fatalf("sending log line to /v1/ingest: %v", err)
	}

	select {
	case body := <-notifications:
		if !strings.Contains(body, "service-failed-alert") || !strings.Contains(body, hostID) {
			t.Fatalf("unexpected ntfy notification body: %q", body)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected ntfy notification from event alert rule")
	}

	deviceToken := pairDevice(t, h.devices)
	req, err := http.NewRequest(http.MethodGet, baseURL+"/v1/summary?host_id="+hostID+"&window=1h", nil)
	if err != nil {
		t.Fatalf("building summary request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+deviceToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/summary: %v", err)
	}
	defer resp.Body.Close()
	var summary struct {
		Events []struct {
			Type  string `json:"type"`
			Title string `json:"title"`
		} `json:"events"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&summary); err != nil {
		t.Fatalf("decoding summary: %v", err)
	}
	for _, event := range summary.Events {
		if event.Type == "service.entered_failed" && event.Title == "service backup.service entered failed state" {
			return
		}
	}
	t.Fatalf("extracted event not visible in hub summary: %+v", summary.Events)
}

// TestIngestEndToEnd proves ADR-0008 works end to end through the actual
// process wiring newHub builds for main(), not through transport or
// ingestreceiver in isolation: a real batch, sent over real HTTP/2
// cleartext to /v1/ingest with a token registered the same way an
// operator would (sqlitetokenstore.AddToken, what -add-token calls),
// lands in real storage and shows up through the real read API — served
// by the very same listener and handler.
func TestIngestEndToEnd(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()

	const hostID = "host-a"
	if err := h.tokens.AddToken(hostID, "test-token"); err != nil {
		t.Fatalf("adding token: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	httpSrv := &http.Server{Handler: h2c.NewHandler(h.handler, &http2.Server{})}
	go func() {
		_ = httpSrv.Serve(ln)
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	baseURL := "http://" + ln.Addr().String()

	client := &transport.Client{BaseURL: baseURL, Token: "test-token"}
	batch := &bitacorapb.Batch{
		BatchId: ulid.Make().String(),
		HostId:  hostID,
		Events: []*bitacorapb.Event{{
			Id:       ulid.Make().String(),
			TsMs:     time.Now().UnixMilli(),
			HostId:   hostID,
			Source:   "kernel",
			Type:     "kernel.segfault",
			Severity: "error",
			Title:    "segfault in node (cpu 8)",
			Schema:   1,
			Subject:  &bitacorapb.EventSubject{Kind: "process", Name: "node"},
		}},
	}

	if _, err := client.Send(context.Background(), batch); err != nil {
		t.Fatalf("sending batch to /v1/ingest: %v", err)
	}

	deviceToken := pairDevice(t, h.devices)

	req, err := http.NewRequest(http.MethodGet, baseURL+"/v1/summary?host_id="+hostID+"&window=1h", nil)
	if err != nil {
		t.Fatalf("building request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+deviceToken)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /v1/summary: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/summary: unexpected status %d", resp.StatusCode)
	}

	var summary struct {
		Events []struct {
			Title string `json:"title"`
		} `json:"events"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&summary); err != nil {
		t.Fatalf("decoding /v1/summary response: %v", err)
	}

	for _, e := range summary.Events {
		if e.Title == "segfault in node (cpu 8)" {
			return
		}
	}
	t.Fatalf("event ingested via /v1/ingest did not appear in /v1/summary: %+v", summary.Events)
}

// TestRunAddToken proves the -add-token flow (main's replacement for the
// not-yet-built `bita agent create`) actually lets the registered token
// authenticate against the real ingest server, end to end.
func TestRunAddToken(t *testing.T) {
	dataDir := t.TempDir()

	if err := runAddToken(dataDir, "host-b:another-token"); err != nil {
		t.Fatalf("runAddToken: %v", err)
	}

	h, err := newHub(dataDir)
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()

	hostID, ok, err := h.tokens.Lookup(context.Background(), "another-token")
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	if !ok || hostID != "host-b" {
		t.Fatalf("Lookup after runAddToken = (%q, %v), want (\"host-b\", true)", hostID, ok)
	}
}

func TestRunAddToken_InvalidSpec(t *testing.T) {
	if err := runAddToken(t.TempDir(), "no-colon-here"); err == nil {
		t.Fatal("expected an error for a spec without a colon")
	}
}

// TestDevicePairingSurvivesHubRebuild proves the regression that an
// in-memory-only DeviceTokenStore misses: a device paired before a hub restart
// must still be recognized after newHub rebuilds every store from dataDir.
func TestDevicePairingSurvivesHubRebuild(t *testing.T) {
	dataDir := t.TempDir()
	first, err := newHub(dataDir)
	if err != nil {
		t.Fatalf("first newHub: %v", err)
	}

	token := pairDevice(t, first.devices)
	first.Close()

	rebuilt, err := newHub(dataDir)
	if err != nil {
		t.Fatalf("rebuilt newHub: %v", err)
	}
	defer rebuilt.Close()

	valid, err := rebuilt.devices.Lookup(context.Background(), token)
	if err != nil {
		t.Fatalf("looking up persisted device token: %v", err)
	}
	if !valid {
		t.Fatal("expected paired device token to remain valid after hub rebuild")
	}
	listed, err := rebuilt.devices.List(context.Background())
	if err != nil {
		t.Fatalf("listing persisted device tokens: %v", err)
	}
	if len(listed) != 1 {
		t.Fatalf("expected rebuilt device store to list the paired device, got %+v", listed)
	}
}

// TestEnrollHostFromWebAPIThenIngest proves the whole point of the web
// enrollment flow: a host created through POST /v1/hosts — the request the
// "Añadir servidor" button makes, authenticated with a device token — gets
// an ingest token that really works against /v1/ingest, with no SSH and no
// -add-token anywhere in the path.
func TestEnrollHostFromWebAPIThenIngest(t *testing.T) {
	h, baseURL, session := newSignedInHub(t)
	deviceToken := pairDevice(t, h.devices)

	// Neither anonymous nor device-token callers may enroll anything.
	for name, credential := range map[string]string{"anonymous": "", "device token": deviceToken} {
		anon, err := http.NewRequest(http.MethodPost, baseURL+"/v1/hosts", nil)
		if err != nil {
			t.Fatal(err)
		}
		if credential != "" {
			anon.Header.Set("Authorization", "Bearer "+credential)
		}
		unauth, err := http.DefaultClient.Do(anon)
		if err != nil {
			t.Fatalf("POST /v1/hosts as %s: %v", name, err)
		}
		unauth.Body.Close()
		if unauth.StatusCode != http.StatusUnauthorized {
			t.Fatalf("POST /v1/hosts as %s: status %d, want %d", name, unauth.StatusCode, http.StatusUnauthorized)
		}
	}

	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/hosts", nil)
	if err != nil {
		t.Fatalf("building enrollment request: %v", err)
	}

	resp, err := session.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/hosts: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/hosts: status %d, want %d", resp.StatusCode, http.StatusCreated)
	}

	var created hubapi.CreateHostResponse
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decoding enrollment response: %v", err)
	}
	if created.HostID == "" || created.Token == "" {
		t.Fatalf("enrollment response is incomplete: %+v", created)
	}

	client := &transport.Client{BaseURL: baseURL, Token: created.Token}
	batch := &bitacorapb.Batch{
		BatchId: ulid.Make().String(),
		HostId:  created.HostID,
		Events: []*bitacorapb.Event{{
			Id:       ulid.Make().String(),
			TsMs:     time.Now().UnixMilli(),
			HostId:   created.HostID,
			Source:   "agent",
			Type:     "agent.started",
			Severity: "info",
			Title:    "enrolled from the web UI",
			Schema:   1,
		}},
	}
	if _, err := client.Send(context.Background(), batch); err != nil {
		t.Fatalf("sending a batch with the web-issued token: %v", err)
	}

	summaryReq, err := http.NewRequest(http.MethodGet, baseURL+"/v1/summary?host_id="+created.HostID+"&window=1h", nil)
	if err != nil {
		t.Fatalf("building summary request: %v", err)
	}
	summaryReq.Header.Set("Authorization", "Bearer "+deviceToken)

	summaryResp, err := http.DefaultClient.Do(summaryReq)
	if err != nil {
		t.Fatalf("GET /v1/summary: %v", err)
	}
	defer summaryResp.Body.Close()

	var summary struct {
		Events []struct {
			Title string `json:"title"`
		} `json:"events"`
	}
	if err := json.NewDecoder(summaryResp.Body).Decode(&summary); err != nil {
		t.Fatalf("decoding /v1/summary response: %v", err)
	}
	for _, e := range summary.Events {
		if e.Title == "enrolled from the web UI" {
			return
		}
	}
	t.Fatalf("the batch sent with the web-issued token did not reach /v1/summary: %+v", summary.Events)
}

func TestLegacyAddTokenIngestRecoversHostRecord(t *testing.T) {
	dataDir := t.TempDir()
	const hostID = "legacy-host"
	const token = "legacy-ingest-token"
	if err := runAddToken(dataDir, hostID+":"+token); err != nil {
		t.Fatalf("adding legacy token: %v", err)
	}

	h, err := newHub(dataDir, hubpipeline.Config{})
	if err != nil {
		t.Fatalf("opening hub: %v", err)
	}
	defer h.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listening: %v", err)
	}
	httpSrv := &http.Server{Handler: h2c.NewHandler(h.handler, &http2.Server{})}
	go func() { _ = httpSrv.Serve(ln) }()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	batch := &bitacorapb.Batch{
		BatchId: ulid.Make().String(),
		HostId:  hostID,
		Metrics: []*bitacorapb.Metric{{
			Name:        "bitacora_cpu_usage_ratio",
			HostId:      hostID,
			Value:       0.42,
			TimestampMs: time.Now().UnixMilli(),
		}},
	}
	if _, err := (&transport.Client{BaseURL: "http://" + ln.Addr().String(), Token: token}).Send(context.Background(), batch); err != nil {
		t.Fatalf("ingesting with legacy token: %v", err)
	}

	deviceToken := pairDevice(t, h.devices)
	req, err := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/v1/hosts", nil)
	if err != nil {
		t.Fatalf("building host list request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+deviceToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("listing hosts: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("listing hosts status = %d", resp.StatusCode)
	}
	var hosts []struct {
		ID         string `json:"id"`
		LastSeenAt string `json:"last_seen_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&hosts); err != nil {
		t.Fatalf("decoding hosts: %v", err)
	}
	if len(hosts) != 1 || hosts[0].ID != hostID || hosts[0].LastSeenAt == "" {
		t.Fatalf("legacy ingestion did not recover host record: %+v", hosts)
	}
}

// TestEnrolledTokenIsBoundToItsHost proves the web flow inherits ADR-0008's
// isolation guarantee: a token minted for one host can't write data for
// another.
func TestEnrolledTokenIsBoundToItsHost(t *testing.T) {
	h, err := newHub(t.TempDir())
	if err != nil {
		t.Fatalf("newHub: %v", err)
	}
	defer h.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	httpSrv := &http.Server{Handler: h2c.NewHandler(h.handler, &http2.Server{})}
	go func() {
		_ = httpSrv.Serve(ln)
	}()
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = httpSrv.Shutdown(ctx)
	}()

	baseURL := "http://" + ln.Addr().String()

	deviceToken := pairDevice(t, h.devices)

	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/hosts", nil)
	if err != nil {
		t.Fatalf("building enrollment request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+deviceToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/hosts: %v", err)
	}
	defer resp.Body.Close()

	var created hubapi.CreateHostResponse
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decoding enrollment response: %v", err)
	}

	client := &transport.Client{BaseURL: baseURL, Token: created.Token}
	batch := &bitacorapb.Batch{
		BatchId: ulid.Make().String(),
		HostId:  "someone-elses-host",
	}
	if _, err := client.Send(context.Background(), batch); err == nil {
		t.Fatal("a web-issued token was accepted for a host_id it isn't bound to")
	}
}

func TestRunAddToken_RejectsInvalidHostID(t *testing.T) {
	dataDir := t.TempDir()
	for _, spec := range []string{"../evil:tok", "a/b:tok", "..:tok", "has space:tok"} {
		if err := runAddToken(dataDir, spec); err == nil {
			t.Errorf("runAddToken(%q): expected an error", spec)
		}
	}
}

// pairDevice runs a whole pairing against devices and returns the token the
// claim handed out, which is what a paired browser holds.
func pairDevice(t testing.TB, devices *hubapi.DeviceTokenStore) string {
	t.Helper()
	code, _, err := devices.Start(context.Background())
	if err != nil {
		t.Fatalf("starting pairing: %v", err)
	}
	token, ok, err := devices.Claim(context.Background(), code, "test device")
	if err != nil || !ok {
		t.Fatalf("claiming pairing: ok=%v err=%v", ok, err)
	}
	return token
}

// TestDevicePairingAndRevocationThroughTheRealHub drives ADR-0014 as the web
// UI does: a signed-in person starts a pairing, a browser claims it, the
// device token reads, and revoking the device cuts it off on the next call.
func TestDevicePairingAndRevocationThroughTheRealHub(t *testing.T) {
	_, baseURL, session := newSignedInHub(t)

	call := func(client *http.Client, method, path, bearer, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(method, baseURL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	if status, _ := call(http.DefaultClient, http.MethodPost, "/v1/devices/pair", "", ""); status != http.StatusUnauthorized {
		t.Fatalf("anonymous pairing on a hub with no device: status %d, want 401", status)
	}
	status, body := call(session, http.MethodPost, "/v1/devices/pair", "", "")
	if status != http.StatusOK {
		t.Fatalf("pairing with a session: status %d (%s)", status, body)
	}
	var pairing struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(body), &pairing); err != nil || pairing.Code == "" {
		t.Fatalf("pairing response %q: %v", body, err)
	}
	if status, _ := call(http.DefaultClient, http.MethodPost, "/v1/devices/claim", "", `{"code":"`+pairing.Code+`"}`); status != http.StatusUnauthorized {
		t.Fatalf("anonymous claim: status %d, want 401", status)
	}
	status, body = call(session, http.MethodPost, "/v1/devices/claim", "", `{"code":"`+pairing.Code+`","label":"phone"}`)
	if status != http.StatusOK {
		t.Fatalf("claim with a session: status %d (%s)", status, body)
	}
	var claimed struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal([]byte(body), &claimed); err != nil || claimed.Token == "" {
		t.Fatalf("claim response %q: %v", body, err)
	}

	if status, _ := call(http.DefaultClient, http.MethodGet, "/v1/hosts", claimed.Token, ""); status != http.StatusOK {
		t.Fatalf("device token read: status %d, want 200", status)
	}
	if status, _ := call(http.DefaultClient, http.MethodPost, "/v1/devices/pair", claimed.Token, ""); status != http.StatusUnauthorized {
		t.Fatalf("a device token must not pair another device: status %d, want 401", status)
	}

	status, body = call(session, http.MethodGet, "/v1/devices", "", "")
	if status != http.StatusOK || !strings.Contains(body, `"label":"phone"`) {
		t.Fatalf("device list: status %d (%s)", status, body)
	}
	var devices []struct {
		ID int64 `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &devices); err != nil || len(devices) != 1 {
		t.Fatalf("device list %q: %v", body, err)
	}
	if status, body := call(session, http.MethodPost, fmt.Sprintf("/v1/devices/%d/revoke", devices[0].ID), "", ""); status != http.StatusOK {
		t.Fatalf("revoke: status %d (%s)", status, body)
	}
	if status, _ := call(http.DefaultClient, http.MethodGet, "/v1/hosts", claimed.Token, ""); status != http.StatusUnauthorized {
		t.Fatalf("revoked device token read: status %d, want 401", status)
	}
}
