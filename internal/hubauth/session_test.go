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
// creates every human session. The session map lives inside sessionStore and
// only its methods may touch the map; its insert method must have exactly one
// caller, mintSession; and only mintSession may build a session value (literal,
// new(session) or a var of type session).
//
// It is a syntactic check over the package's non-test files, not a proof. It
// does not catch a method value taken and called later (f := s.insert; f(...)),
// reflection or unsafe, a value copied from an existing session and mutated,
// or a second type that wraps its own map of sessions.
func TestSessionsAreMintedOnlyByMintSession(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	violations := map[string]bool{}
	var insertCallers []string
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
			isStoreMethod := receiverType(fn) == "sessionStore"
			isMinter := receiverType(fn) == "Authenticator" && fn.Name.Name == "mintSession"
			where := name + ": " + fn.Name.Name
			ast.Inspect(fn.Body, func(node ast.Node) bool {
				switch n := node.(type) {
				case *ast.SelectorExpr:
					if n.Sel.Name == "entries" && !isStoreMethod {
						violations[where+" (touches the session map outside sessionStore)"] = true
					}
				case *ast.CallExpr:
					if selects(n.Fun, "insert") {
						insertCallers = append(insertCallers, where)
					}
					if ident, ok := n.Fun.(*ast.Ident); ok && ident.Name == "new" && len(n.Args) == 1 && isSessionType(n.Args[0]) && !isMinter {
						violations[where+" (new(session))"] = true
					}
				case *ast.CompositeLit:
					if isSessionType(n.Type) && !isMinter {
						violations[where+" (builds a session literal)"] = true
					}
				case *ast.ValueSpec:
					if isSessionType(n.Type) && !isMinter {
						violations[where+" (declares a session variable)"] = true
					}
				}
				return true
			})
		}
	}
	if len(insertCallers) != 1 || insertCallers[0] != "session.go: mintSession" {
		t.Errorf("sessionStore.insert must have exactly one caller, mintSession in session.go; got %v", insertCallers)
	}
	var offenders []string
	for site := range violations {
		offenders = append(offenders, site)
	}
	sort.Strings(offenders)
	if len(offenders) > 0 {
		t.Fatalf("sessions must be created only by mintSession (ADR-0035 §6); also created or stored in:\n  %s", strings.Join(offenders, "\n  "))
	}
}

// receiverType is the receiver's type name of a method, or "" for a function.
func receiverType(fn *ast.FuncDecl) string {
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return ""
	}
	expr := fn.Recv.List[0].Type
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	if ident, ok := expr.(*ast.Ident); ok {
		return ident.Name
	}
	return ""
}

func isSessionType(expr ast.Expr) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && ident.Name == "session"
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
			if len(auth.sessions.entries) != 0 {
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
