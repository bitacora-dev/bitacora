package hubauth

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestSessionsAreMintedOnlyByMintSession enforces ADR-0035 §6: one function
// creates every human session. Any other function in this package that
// stores into the session map, or builds a session value, fails the test.
func TestSessionsAreMintedOnlyByMintSession(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	minters := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		file, err := parser.ParseFile(fset, name, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.AssignStmt:
					for _, lhs := range n.Lhs {
						if index, ok := lhs.(*ast.IndexExpr); ok && selects(index.X, "sessions") {
							minters[name+": "+fn.Name.Name+" (stores into sessions)"] = fn.Name.Name == "mintSession"
						}
					}
				case *ast.CompositeLit:
					if ident, ok := n.Type.(*ast.Ident); ok && ident.Name == "session" {
						minters[name+": "+fn.Name.Name+" (builds a session)"] = fn.Name.Name == "mintSession"
					}
				}
				return true
			})
		}
	}
	if len(minters) == 0 {
		t.Fatal("found no place that creates a session; the check is not looking at the right code")
	}
	var offenders []string
	for site, isMinter := range minters {
		if !isMinter {
			offenders = append(offenders, site)
		}
	}
	sort.Strings(offenders)
	if len(offenders) > 0 {
		t.Fatalf("sessions must be created only by mintSession (ADR-0035 §6); also created in:\n  %s", strings.Join(offenders, "\n  "))
	}
}

func selects(expr ast.Expr, field string) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	return ok && selector.Sel.Name == field
}

func TestMintSessionRefusesAnInconsistentGrant(t *testing.T) {
	generation := uint64(7)
	operator := Identity{Source: sourceLocal, Subject: localOperatorSubject, Name: "Local operator"}
	person := Identity{Source: sourceOIDC, Subject: "invented-subject"}
	for name, grant := range map[string]sessionGrant{
		"local without a generation":  {identity: operator, method: methodPassword, scope: wholeInstallationScope},
		"local with an OIDC method":   {identity: operator, method: methodOIDC, scope: wholeInstallationScope, generation: &generation},
		"local with another subject":  {identity: Identity{Source: sourceLocal, Subject: "local:someone"}, method: methodPassword, scope: wholeInstallationScope, generation: &generation},
		"local with a narrower scope": {identity: operator, method: methodPassword, scope: HostScope{AllHosts: HostCapabilities{View: true}}, generation: &generation},
		"OIDC with a generation":      {identity: person, method: methodOIDC, scope: wholeInstallationScope, generation: &generation},
		"OIDC with a local method":    {identity: person, method: methodSetup, scope: wholeInstallationScope},
		"OIDC without a subject":      {identity: Identity{Source: sourceOIDC}, method: methodOIDC, scope: wholeInstallationScope},
		"an unknown source":           {identity: Identity{Source: "device", Subject: "x"}, method: methodPassword, scope: wholeInstallationScope, generation: &generation},
		"an unknown method":           {identity: operator, method: "magic", scope: wholeInstallationScope, generation: &generation},
	} {
		t.Run(name, func(t *testing.T) {
			auth, err := NewWithLocal(context.Background(), Config{}, initializedStoreOnly(t))
			if err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			if err := auth.mintSession(rec, httptest.NewRequest(http.MethodPost, "/", nil), grant); err == nil {
				t.Fatal("mintSession accepted the grant")
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Error("a refused grant still set a cookie")
			}
			if len(auth.sessions) != 0 {
				t.Error("a refused grant still stored a session")
			}
		})
	}
}

func initializedStoreOnly(t *testing.T) *LocalStore {
	t.Helper()
	store, _ := initializedLocalStore(t, time.Unix(1_700_000_000, 0).UTC())
	return store
}

func TestMintSessionAppliesTheLifetimeOfEachSource(t *testing.T) {
	now := time.Unix(1_700_000_000, 0).UTC()
	auth, err := NewWithLocal(context.Background(), Config{}, initializedStoreOnly(t))
	if err != nil {
		t.Fatal(err)
	}
	auth.now = func() time.Time { return now }
	auth.ttl = 90 * time.Minute // as if BITACORA_OIDC_SESSION_TTL were set
	generation := uint64(1)
	for _, tc := range []struct {
		grant sessionGrant
		ttl   time.Duration
	}{
		{sessionGrant{identity: Identity{Source: sourceLocal, Subject: localOperatorSubject, Name: "Local operator"}, method: methodPassword, scope: wholeInstallationScope, generation: &generation}, 12 * time.Hour},
		{sessionGrant{identity: Identity{Source: sourceLocal, Subject: localOperatorSubject, Name: "Local operator"}, method: methodSetup, scope: wholeInstallationScope, generation: &generation, setupKind: SetupInstall}, 12 * time.Hour},
		{sessionGrant{identity: Identity{Source: sourceOIDC, Subject: "invented-subject"}, method: methodOIDC, scope: wholeInstallationScope}, 90 * time.Minute},
	} {
		t.Run(tc.grant.method, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if err := auth.mintSession(rec, httptest.NewRequest(http.MethodPost, "/", nil), tc.grant); err != nil {
				t.Fatal(err)
			}
			cookie := sessionCookieOf(t, rec.Result().Cookies())
			assertSessionCookie(t, cookie, true, tc.ttl, now, 0)
			s := storedSession(t, auth, cookie)
			if !s.expiresAt.Equal(now.Add(tc.ttl)) || s.method != tc.grant.method || !sameScope(s.scope, wholeInstallationScope) {
				t.Errorf("stored session = %+v", s)
			}
			if (s.localGeneration == nil) != (tc.grant.generation == nil) {
				t.Errorf("stored generation = %v, grant %v", s.localGeneration, tc.grant.generation)
			}
		})
	}
}
