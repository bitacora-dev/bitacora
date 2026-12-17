package hubapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"testing"

	"github.com/bitacora-dev/bitacora/internal/hubauth"
)

// POST /v1/hosts mints a credential for a host that does not exist yet. It
// must not become a second way to add one to an existing host, which
// enrollment already refuses; replacing a host is a rotation or a code
// issued for that host.

func (f *enrollFixture) createHost(t *testing.T, body string) (int, string) {
	t.Helper()
	rec := postHosts(t, f.srv, asOperator, body)
	return rec.Code, rec.Body.String()
}

func assertHostAlreadyEnrolled(t *testing.T, status int, body string) {
	t.Helper()
	if status != http.StatusConflict {
		t.Fatalf("status = %d, want %d (body %q)", status, http.StatusConflict, body)
	}
	var got struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil || got.Code != EnrollErrorHostAlreadyEnrolled {
		t.Fatalf("body = %q, want the stable code %s", body, EnrollErrorHostAlreadyEnrolled)
	}
}

func TestCreateHostRefusesAnExistingHostAndWritesNothing(t *testing.T) {
	f := newEnrollFixture(t)
	original := f.enrollOK(t, f.issue(t, "production-db", ""), "01JEXISTING")

	status, body := f.createHost(t, `{"host_id":"01JEXISTING","name":"renamed"}`)
	assertHostAlreadyEnrolled(t, status, body)
	if n := f.tokenCount(t, "01JEXISTING"); n != 1 {
		t.Fatalf("tokens = %d, want 1", n)
	}
	if !f.authenticates(t, original.Token, "01JEXISTING") {
		t.Fatal("the original credential stopped working")
	}
	if name, _ := f.hostName(t, "01JEXISTING"); name != "production-db" {
		t.Fatalf("host name = %q, want production-db", name)
	}
}

func TestCreateHostRefusesAHostWithOnlyRevokedTokens(t *testing.T) {
	f := newEnrollFixture(t)
	f.enrollOK(t, f.issue(t, "gone", ""), "01JGONE")
	if _, err := f.tokens.RevokeHostTokens(context.Background(), "01JGONE"); err != nil {
		t.Fatal(err)
	}
	status, body := f.createHost(t, `{"host_id":"01JGONE"}`)
	assertHostAlreadyEnrolled(t, status, body)
	if n := f.tokenCount(t, "01JGONE"); n != 1 {
		t.Fatalf("tokens = %d, want 1", n)
	}
}

func TestCreateHostRefusesAHostKnownOnlyToTheHostTable(t *testing.T) {
	f := newEnrollFixture(t)
	if err := f.hosts.CreateHost(context.Background(), "01JLEGACY", "legacy"); err != nil {
		t.Fatal(err)
	}
	status, body := f.createHost(t, `{"host_id":"01JLEGACY","name":"intruder"}`)
	assertHostAlreadyEnrolled(t, status, body)
	if n := f.tokenCount(t, "01JLEGACY"); n != 0 {
		t.Fatalf("tokens = %d, want 0", n)
	}
	if name, _ := f.hostName(t, "01JLEGACY"); name != "legacy" {
		t.Fatalf("host name = %q, want legacy", name)
	}
}

func TestCreateHostStillCreatesFreshAndGeneratedHosts(t *testing.T) {
	f := newEnrollFixture(t)
	for _, body := range []string{`{"host_id":"01JFRESH","name":"fresh"}`, `{"name":"generated"}`, ``} {
		status, out := f.createHost(t, body)
		if status != http.StatusCreated {
			t.Fatalf("body %q: status = %d (%s)", body, status, out)
		}
		var got CreateHostResponse
		if err := json.Unmarshal([]byte(out), &got); err != nil || !f.authenticates(t, got.Token, got.HostID) {
			t.Fatalf("body %q: token does not authenticate (%v)", body, err)
		}
	}
	if name, _ := f.hostName(t, "01JFRESH"); name != "fresh" {
		t.Fatalf("host name = %q, want fresh", name)
	}
}

func TestCreateHostAnswersWithTheTokenWhenTheHostRecordWriteFails(t *testing.T) {
	f := newEnrollFixture(t)
	f.srv.HostRecords = failingCreateHost{HostRecordStore: f.hosts}
	status, out := f.createHost(t, `{"host_id":"01JFRESH"}`)
	if status != http.StatusCreated {
		t.Fatalf("status = %d (%s), want 201: the credential is already committed", status, out)
	}
	var got CreateHostResponse
	_ = json.Unmarshal([]byte(out), &got)
	if !f.authenticates(t, got.Token, "01JFRESH") {
		t.Fatal("the returned token does not authenticate")
	}
}

func TestConcurrentCreateHostForTheSameNewIDHasOneWinner(t *testing.T) {
	f := newEnrollFixture(t)
	const racers = 8
	statuses := make([]int, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			statuses[i], _ = f.createHost(t, fmt.Sprintf(`{"host_id":"01JCONTESTED","name":"racer-%d"}`, i))
		}()
	}
	close(start)
	wg.Wait()

	created, refused := 0, 0
	for _, s := range statuses {
		switch s {
		case http.StatusCreated:
			created++
		case http.StatusConflict:
			refused++
		}
	}
	if created != 1 || refused != racers-1 {
		t.Fatalf("statuses = %v, want one 201 and %d 409", statuses, racers-1)
	}
	if n := f.tokenCount(t, "01JCONTESTED"); n != 1 {
		t.Fatalf("tokens = %d, want 1", n)
	}
}

// An operator who may operate only some hosts must not learn, through this
// route, whether a host outside that set exists: both answers are the same
// 404, byte for byte, and neither writes anything.
func TestCreateHostScopedOperatorSeesNoExistenceOutsideTheirScope(t *testing.T) {
	f := newEnrollFixture(t)
	f.enrollOK(t, f.issue(t, "someone-elses", ""), "01JOUTOFSCOPEOLD")
	original := f.tokenCount(t, "01JOUTOFSCOPEOLD")
	f.enrollOK(t, f.issue(t, "mine", ""), "01JINSCOPEOLD")

	f.srv.Humans = fakeHumanIdentity{identity: localOperator}
	f.srv.HostScopes = assignedScopes{localOperator.Subject: {Hosts: map[string]hubauth.HostCapabilities{
		"01JINSCOPEOLD": {View: true, Operate: true},
		"01JINSCOPENEW": {View: true, Operate: true},
	}}}

	existsStatus, existsBody := f.createHost(t, `{"host_id":"01JOUTOFSCOPEOLD","name":"x"}`)
	unknownStatus, unknownBody := f.createHost(t, `{"host_id":"01JOUTOFSCOPENEW","name":"x"}`)
	if existsStatus != http.StatusNotFound || unknownStatus != http.StatusNotFound {
		t.Fatalf("out of scope: existing = %d, unknown = %d, want 404 for both", existsStatus, unknownStatus)
	}
	if existsBody != unknownBody {
		t.Fatalf("bodies differ: existing %q, unknown %q", existsBody, unknownBody)
	}
	if n := f.tokenCount(t, "01JOUTOFSCOPEOLD"); n != original {
		t.Fatalf("tokens of the out-of-scope host = %d, want %d", n, original)
	}
	if n := f.tokenCount(t, "01JOUTOFSCOPENEW"); n != 0 {
		t.Fatalf("a token was written for an out-of-scope id: %d", n)
	}

	status, body := f.createHost(t, `{"host_id":"01JINSCOPEOLD"}`)
	assertHostAlreadyEnrolled(t, status, body)
	if status, body := f.createHost(t, `{"host_id":"01JINSCOPENEW"}`); status != http.StatusCreated {
		t.Fatalf("in-scope new id: status = %d (%s), want 201", status, body)
	}
}
