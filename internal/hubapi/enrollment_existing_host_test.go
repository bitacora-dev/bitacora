package hubapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bitacora-dev/bitacora/internal/storage"
	"github.com/bitacora-dev/bitacora/internal/transport/sqlitetokenstore"
)

// These tests run the enrollment routes against the real token store and the
// real relational host store, because the property under test — a generic
// code can only create a host, and a host-bound code replaces every previous
// credential atomically — lives in how the two stores are used, not in the
// handler alone.

type enrollFixture struct {
	srv    *Server
	tokens *sqlitetokenstore.Store
	hosts  *storage.SQLiteStore
	ips    int
	mu     sync.Mutex
}

func newEnrollFixture(t *testing.T) *enrollFixture {
	t.Helper()
	tokens, err := sqlitetokenstore.New(t.TempDir() + "/tokens.db")
	if err != nil {
		t.Fatalf("opening token store: %v", err)
	}
	t.Cleanup(func() { tokens.Close() })
	hosts, err := storage.NewSQLiteStore(t.TempDir())
	if err != nil {
		t.Fatalf("opening host store: %v", err)
	}
	t.Cleanup(func() { hosts.Close() })

	return &enrollFixture{
		tokens: tokens,
		hosts:  hosts,
		srv: &Server{
			Devices:     NewDeviceTokenStore(),
			Humans:      sessionHeaderHuman{},
			Hosts:       tokens,
			Tokens:      tokens,
			Enrollments: tokens,
			HostRecords: hosts,
		},
	}
}

// issue mints a code through the real route. hostID == "" is a generic code.
func (f *enrollFixture) issue(t *testing.T, name, hostID string) string {
	t.Helper()
	body := fmt.Sprintf(`{"name":%q,"host_id":%q}`, name, hostID)
	rec := post(t, f.srv, "/v1/enrollments", asOperator, body)
	if rec.Code != http.StatusCreated {
		t.Fatalf("issuing code: status %d (%s)", rec.Code, rec.Body.String())
	}
	var issued CreateEnrollmentResponse
	if err := json.NewDecoder(rec.Body).Decode(&issued); err != nil {
		t.Fatalf("decoding issued code: %v", err)
	}
	return issued.Code
}

// enroll redeems a code from a fresh source address each time, so the
// per-IP budget of the route never interferes with what is being tested.
func (f *enrollFixture) enroll(code, hostID string) *httptest.ResponseRecorder {
	f.mu.Lock()
	f.ips++
	addr := fmt.Sprintf("10.%d.%d.%d:4000", f.ips>>16&255, f.ips>>8&255, f.ips&255)
	f.mu.Unlock()

	req := httptest.NewRequest(http.MethodPost, "/v1/enroll", strings.NewReader(fmt.Sprintf(`{"code":%q,"host_id":%q}`, code, hostID)))
	req.RemoteAddr = addr
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	return rec
}

func (f *enrollFixture) enrollOK(t *testing.T, code, hostID string) EnrollResponse {
	t.Helper()
	rec := f.enroll(code, hostID)
	if rec.Code != http.StatusCreated {
		t.Fatalf("enroll: status %d (%s)", rec.Code, rec.Body.String())
	}
	var got EnrollResponse
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatalf("decoding: %v", err)
	}
	return got
}

// authenticates is the real ingest auth question: does this token still map
// to this host.
func (f *enrollFixture) authenticates(t *testing.T, token, hostID string) bool {
	t.Helper()
	got, ok, err := f.tokens.Lookup(context.Background(), token)
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	return ok && got == hostID
}

func (f *enrollFixture) tokenCount(t *testing.T, hostID string) int {
	t.Helper()
	all, err := f.tokens.ListTokens(context.Background())
	if err != nil {
		t.Fatalf("listing tokens: %v", err)
	}
	n := 0
	for _, token := range all {
		if token.HostID == hostID {
			n++
		}
	}
	return n
}

func (f *enrollFixture) hostName(t *testing.T, hostID string) (string, bool) {
	t.Helper()
	all, err := f.hosts.ListHosts(context.Background())
	if err != nil {
		t.Fatalf("listing hosts: %v", err)
	}
	for _, host := range all {
		if host.ID == hostID {
			return host.Name, true
		}
	}
	return "", false
}

func TestGenericCodeCreatesAHostThatDoesNotExistYet(t *testing.T) {
	f := newEnrollFixture(t)
	got := f.enrollOK(t, f.issue(t, "web-1", ""), "01JBRANDNEW")
	if got.HostID != "01JBRANDNEW" || !f.authenticates(t, got.Token, "01JBRANDNEW") {
		t.Fatalf("response = %+v, want the presented host_id with a working token", got)
	}
	if name, ok := f.hostName(t, "01JBRANDNEW"); !ok || name != "web-1" {
		t.Fatalf("host record = %q (exists %v), want web-1", name, ok)
	}

	generated := f.enrollOK(t, f.issue(t, "web-2", ""), "")
	if generated.HostID == "" || !f.authenticates(t, generated.Token, generated.HostID) {
		t.Fatalf("generated enrollment = %+v", generated)
	}
}

func TestGenericCodeRefusesAnExistingHostAndLeavesItUntouched(t *testing.T) {
	f := newEnrollFixture(t)
	original := f.enrollOK(t, f.issue(t, "production-db", ""), "01JEXISTING")

	rec := f.enroll(f.issue(t, "something-else", ""), "01JEXISTING")
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d (body %q)", rec.Code, http.StatusConflict, rec.Body.String())
	}
	var body struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != "host_already_enrolled" {
		t.Fatalf("body = %q, want the stable code host_already_enrolled", rec.Body.String())
	}
	if n := f.tokenCount(t, "01JEXISTING"); n != 1 {
		t.Fatalf("tokens for the existing host = %d, want 1: the refusal must not add a credential", n)
	}
	if name, _ := f.hostName(t, "01JEXISTING"); name != "production-db" {
		t.Fatalf("host name = %q, want production-db: the refusal must not rename the host", name)
	}
	if !f.authenticates(t, original.Token, "01JEXISTING") {
		t.Fatal("the original credential stopped working")
	}
}

// One valid generic code yields at most one existence answer: probing host
// ids with it would otherwise turn the holder of a code into an oracle.
func TestRefusedGenericRedemptionConsumesTheCode(t *testing.T) {
	f := newEnrollFixture(t)
	f.enrollOK(t, f.issue(t, "existing", ""), "01JEXISTING")

	code := f.issue(t, "typo", "")
	if rec := f.enroll(code, "01JEXISTING"); rec.Code != http.StatusConflict {
		t.Fatalf("first attempt status = %d, want %d", rec.Code, http.StatusConflict)
	}
	if rec := f.enroll(code, "01JBRANDNEW"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("second attempt status = %d, want %d: the refusal must spend the code", rec.Code, http.StatusUnauthorized)
	}
}

func TestRefusedGenericRedemptionConsumesTheCodeForAHostKnownOnlyToTheHostTable(t *testing.T) {
	f := newEnrollFixture(t)
	if err := f.hosts.CreateHost(context.Background(), "01JLEGACY", "legacy"); err != nil {
		t.Fatal(err)
	}
	code := f.issue(t, "probe", "")
	if rec := f.enroll(code, "01JLEGACY"); rec.Code != http.StatusConflict {
		t.Fatalf("first attempt status = %d, want %d", rec.Code, http.StatusConflict)
	}
	if rec := f.enroll(code, "01JBRANDNEW"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("second attempt status = %d, want %d", rec.Code, http.StatusUnauthorized)
	}
}

func TestExistenceIsNotRevealedWithoutAValidCode(t *testing.T) {
	f := newEnrollFixture(t)
	f.enrollOK(t, f.issue(t, "existing", ""), "01JEXISTING")

	known := f.enroll("not-a-code", "01JEXISTING")
	unknown := f.enroll("not-a-code", "01JNEVERSEEN")
	if known.Code != http.StatusUnauthorized || known.Code != unknown.Code || known.Body.String() != unknown.Body.String() {
		t.Fatalf("known host answered %d %q, unknown host answered %d %q: they must be indistinguishable without a valid code",
			known.Code, known.Body.String(), unknown.Code, unknown.Body.String())
	}
}

func TestGenericCodeRefusesAHostWhoseTokensWereAllRevoked(t *testing.T) {
	f := newEnrollFixture(t)
	original := f.enrollOK(t, f.issue(t, "decommissioned", ""), "01JGONE")
	if _, err := f.tokens.RevokeHostTokens(context.Background(), "01JGONE"); err != nil {
		t.Fatalf("revoking: %v", err)
	}

	if rec := f.enroll(f.issue(t, "new-machine", ""), "01JGONE"); rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d: a revoked host keeps its history and is not re-creatable", rec.Code, http.StatusConflict)
	}
	if f.authenticates(t, original.Token, "01JGONE") {
		t.Fatal("a revoked credential authenticates")
	}
	if n := f.tokenCount(t, "01JGONE"); n != 1 {
		t.Fatalf("tokens = %d, want 1", n)
	}
}

func TestGenericCodeRefusesAHostKnownOnlyToTheHostTable(t *testing.T) {
	f := newEnrollFixture(t)
	if err := f.hosts.CreateHost(context.Background(), "01JLEGACY", "legacy"); err != nil {
		t.Fatalf("creating host record: %v", err)
	}
	if rec := f.enroll(f.issue(t, "intruder", ""), "01JLEGACY"); rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusConflict)
	}
	if name, _ := f.hostName(t, "01JLEGACY"); name != "legacy" {
		t.Fatalf("host name = %q, want legacy", name)
	}
	if n := f.tokenCount(t, "01JLEGACY"); n != 0 {
		t.Fatalf("tokens = %d, want 0", n)
	}
}

func TestBoundCodeReplacesTheHostAndRevokesEveryPreviousCredential(t *testing.T) {
	f := newEnrollFixture(t)
	first := f.enrollOK(t, f.issue(t, "web-1", ""), "01JEXISTING")
	rotated, err := f.tokens.RotateHostTokens(context.Background(), "01JEXISTING", "", "second-token", 15*60*1e9)
	if err != nil || rotated.ID == 0 {
		t.Fatalf("rotating: %v", err)
	}
	if !f.authenticates(t, first.Token, "01JEXISTING") || !f.authenticates(t, "second-token", "01JEXISTING") {
		t.Fatal("precondition: both credentials should be live during the grace window")
	}

	replaced := f.enrollOK(t, f.issue(t, "web-1-reinstalled", "01JEXISTING"), "")
	if replaced.HostID != "01JEXISTING" {
		t.Fatalf("host_id = %q, want 01JEXISTING", replaced.HostID)
	}
	if f.authenticates(t, first.Token, "01JEXISTING") || f.authenticates(t, "second-token", "01JEXISTING") {
		t.Fatal("a previous credential still authenticates after the replacement")
	}
	if !f.authenticates(t, replaced.Token, "01JEXISTING") {
		t.Fatal("the new credential does not authenticate")
	}
}

func TestBoundCodeRevivesARevokedHost(t *testing.T) {
	f := newEnrollFixture(t)
	f.enrollOK(t, f.issue(t, "web-1", ""), "01JREVOKED")
	if _, err := f.tokens.RevokeHostTokens(context.Background(), "01JREVOKED"); err != nil {
		t.Fatalf("revoking: %v", err)
	}
	replaced := f.enrollOK(t, f.issue(t, "web-1", "01JREVOKED"), "01JREVOKED")
	if !f.authenticates(t, replaced.Token, "01JREVOKED") {
		t.Fatal("the new credential does not authenticate")
	}
}

func TestBoundCodeForOneHostCannotEnrollAnother(t *testing.T) {
	f := newEnrollFixture(t)
	victim := f.enrollOK(t, f.issue(t, "victim", ""), "01JVICTIM")

	rec := f.enroll(f.issue(t, "mine", "01JMINE"), "01JVICTIM")
	if rec.Code != http.StatusUnauthorized || !strings.Contains(rec.Body.String(), enrollRejection) {
		t.Fatalf("status = %d body %q, want the generic rejection", rec.Code, rec.Body.String())
	}
	if n := f.tokenCount(t, "01JVICTIM"); n != 1 || !f.authenticates(t, victim.Token, "01JVICTIM") {
		t.Fatalf("the victim host was touched (tokens=%d)", n)
	}
	if n := f.tokenCount(t, "01JMINE"); n != 0 {
		t.Fatalf("tokens for the code's own host = %d, want 0", n)
	}
}

func TestConcurrentGenericCodesForTheSameNewHostYieldExactlyOneWinner(t *testing.T) {
	f := newEnrollFixture(t)
	const racers = 8
	codes := make([]string, racers)
	for i := range codes {
		codes[i] = f.issue(t, fmt.Sprintf("racer-%d", i), "")
	}

	statuses := make([]int, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// 503 is the hub shedding Argon2id load, not an answer about the
			// host: retry until the request is actually decided.
			for {
				statuses[i] = f.enroll(codes[i], "01JCONTESTED").Code
				if statuses[i] != http.StatusServiceUnavailable {
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	created, refused := 0, 0
	for _, status := range statuses {
		switch status {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			refused++
		}
	}
	if created != 1 || refused != racers-1 {
		t.Fatalf("statuses = %v, want exactly one 201 and %d 409", statuses, racers-1)
	}
	if n := f.tokenCount(t, "01JCONTESTED"); n != 1 {
		t.Fatalf("tokens for the contested host = %d, want 1", n)
	}
}

func TestEnrollFailsClosedWhenTheHostRecordLookupFails(t *testing.T) {
	f := newEnrollFixture(t)
	f.srv.HostRecords = failingHostExists{HostRecordStore: f.hosts}
	code := f.issue(t, "web", "")

	if rec := f.enroll(code, "01JHOST"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	if n := f.tokenCount(t, "01JHOST"); n != 0 {
		t.Fatalf("tokens = %d, want 0: no credential may be issued when existence is unknown", n)
	}
}

type failingHostExists struct{ HostRecordStore }

func (failingHostExists) HostExists(context.Context, string) (bool, error) {
	return false, fmt.Errorf("host table unavailable")
}

func (f *enrollFixture) activeTokens(t *testing.T, hostID string) int {
	t.Helper()
	all, err := f.tokens.ListTokens(context.Background())
	if err != nil {
		t.Fatalf("listing tokens: %v", err)
	}
	n := 0
	for _, token := range all {
		if token.HostID == hostID && token.Active(time.Now()) {
			n++
		}
	}
	return n
}

// The new credential is committed together with the revocation of the old
// ones, so the answer must carry it even when the host record cannot be
// written afterwards: dropping it would leave the agent locked out.
func TestBoundEnrollmentAnswersWithTheTokenWhenTheHostRecordWriteFails(t *testing.T) {
	f := newEnrollFixture(t)
	old := f.enrollOK(t, f.issue(t, "web", ""), "01JEXISTING")
	f.srv.HostRecords = failingCreateHost{HostRecordStore: f.hosts}

	got := f.enrollOK(t, f.issue(t, "web", "01JEXISTING"), "")
	if !f.authenticates(t, got.Token, "01JEXISTING") {
		t.Fatal("the returned token does not authenticate")
	}
	if f.authenticates(t, old.Token, "01JEXISTING") {
		t.Fatal("the old token still authenticates")
	}
}

type failingCreateHost struct{ HostRecordStore }

func (failingCreateHost) CreateHost(context.Context, string, string) error {
	return fmt.Errorf("host table unavailable")
}

// A bound code replaces the credential, not the operator's chosen name.
func TestBoundEnrollmentKeepsTheNameOfAnExistingHostRecord(t *testing.T) {
	f := newEnrollFixture(t)
	f.enrollOK(t, f.issue(t, "production-db", ""), "01JEXISTING")

	f.enrollOK(t, f.issue(t, "", "01JEXISTING"), "")
	if name, _ := f.hostName(t, "01JEXISTING"); name != "production-db" {
		t.Fatalf("host name = %q, want production-db", name)
	}
}

func TestBoundEnrollmentCreatesAMissingHostRecord(t *testing.T) {
	f := newEnrollFixture(t)
	f.enrollOK(t, f.issue(t, "fresh", "01JPREASSIGNED"), "")
	if name, ok := f.hostName(t, "01JPREASSIGNED"); !ok || name != "fresh" {
		t.Fatalf("host record = %q (exists %v), want fresh", name, ok)
	}
}

func TestSameBoundCodeRedeemedConcurrentlyHasOneWinner(t *testing.T) {
	f := newEnrollFixture(t)
	f.enrollOK(t, f.issue(t, "web", ""), "01JEXISTING")
	code := f.issue(t, "web", "01JEXISTING")

	const racers = 6
	statuses := make([]int, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range statuses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for {
				statuses[i] = f.enroll(code, "").Code
				if statuses[i] != http.StatusServiceUnavailable {
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	created := 0
	for _, status := range statuses {
		if status == http.StatusCreated {
			created++
		}
	}
	if created != 1 {
		t.Fatalf("statuses = %v, want exactly one 201", statuses)
	}
	if n := f.activeTokens(t, "01JEXISTING"); n != 1 {
		t.Fatalf("active tokens = %d, want 1", n)
	}
}

func TestGenericAndBoundCodesRacingForTheSameNewHostLeaveOneActiveToken(t *testing.T) {
	f := newEnrollFixture(t)
	generic := f.issue(t, "generic", "")
	bound := f.issue(t, "bound", "01JCONTESTED")

	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, attempt := range []struct{ code, presented string }{{generic, "01JCONTESTED"}, {bound, ""}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for f.enroll(attempt.code, attempt.presented).Code == http.StatusServiceUnavailable {
			}
		}()
	}
	close(start)
	wg.Wait()

	if n := f.activeTokens(t, "01JCONTESTED"); n != 1 {
		t.Fatalf("active tokens = %d, want exactly 1 whichever code won", n)
	}
}
