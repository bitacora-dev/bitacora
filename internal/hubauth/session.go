package hubauth

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/bitacora-dev/bitacora/internal/websecurity"
)

// Sign-in methods a session can be minted for (ADR-0035 §6). The method
// decides which sources may use it and which audit line records it.
const (
	methodPassword = "password"
	methodOIDC     = "oidc"
	methodSetup    = "setup"
)

// wholeInstallationScope is view and operate on every host: what both human
// sources grant today (ADR-0023). A grant states it explicitly so a session
// can never be minted with a scope that differs from what ScopeFor will
// answer for its identity.
var wholeInstallationScope = HostScope{AllHosts: HostCapabilities{View: true, Operate: true}}

// localOperatorIdentity is the identity of every local session.
func localOperatorIdentity() Identity {
	return Identity{Source: sourceLocal, Subject: localOperatorSubject, Name: "Local operator"}
}

// sessionStore is accessed under Authenticator.mu.
type sessionStore struct {
	entries map[string]session
}

func (s *sessionStore) insert(id string, value session) { s.entries[id] = value }
func (s *sessionStore) get(id string) (session, bool)   { value, ok := s.entries[id]; return value, ok }
func (s *sessionStore) remove(id string)                { delete(s.entries, id) }
func (s *sessionStore) revokeLocal() {
	for id, value := range s.entries {
		if value.localGeneration != nil {
			s.remove(id)
		}
	}
}
func (s *sessionStore) sweep(now time.Time) {
	for id, value := range s.entries {
		if now.After(value.expiresAt) {
			s.remove(id)
		}
	}
}

// sessionGrant is everything mintSession needs to create one human session.
type sessionGrant struct {
	identity Identity
	method   string
	scope    HostScope
	// generation is the local credential generation the session is bound
	// to. It is mandatory for the local source, so a credential change
	// always revokes the session, and forbidden for OIDC, whose lifecycle
	// belongs to the identity provider.
	generation *uint64
	// emailVerified is the OIDC email_verified claim, kept so the allowlist
	// can be re-evaluated against the live session.
	emailVerified bool
	// revokeLocal drops every other local session in the same critical
	// section, for a redemption that replaced the credential they belong to.
	revokeLocal bool
	// setupKind names the redeemed token in the setup audit line.
	setupKind SetupKind
}

// mintSession is the only place a human session is created (ADR-0035 §6). It
// validates the grant, applies the lifetime of the source (12 h local, the
// configured TTL for OIDC), stores the session, writes the audit line and sets
// the cookie. On error nothing is stored, logged or set, except that a
// requested revokeLocal still happens: the credential those sessions belong
// to is already gone.
func (a *Authenticator) mintSession(w http.ResponseWriter, r *http.Request, grant sessionGrant) error {
	err := grant.validate()
	var sid string
	if err == nil {
		sid, err = randomToken()
	}
	ttl := a.sessionTTL(grant.identity.Source)
	a.mu.Lock()
	if grant.revokeLocal {
		a.sessions.revokeLocal()
	}
	if err == nil {
		a.sweepLocked()
		stored := session{
			identity:      grant.identity,
			method:        grant.method,
			scope:         grant.scope,
			expiresAt:     a.now().Add(ttl),
			emailVerified: grant.emailVerified,
		}
		if grant.generation != nil {
			generation := *grant.generation
			stored.localGeneration = &generation
		}
		a.sessions.insert(sid, stored)
	}
	a.mu.Unlock()
	if err != nil {
		return err
	}
	slog.Info("authentication event", grant.auditAttrs(websecurity.ClientIPString(r))...)
	http.SetCookie(w, a.cookie(sessionCookie, sid, ttl))
	return nil
}

// sessionTTL is the absolute lifetime of a session from source.
func (a *Authenticator) sessionTTL(source string) time.Duration {
	if source == sourceOIDC {
		return a.ttl
	}
	return DefaultSessionTTL
}

func (g sessionGrant) validate() error {
	switch g.identity.Source {
	case sourceLocal:
		if g.identity.Subject != localOperatorSubject {
			return fmt.Errorf("a local session must be for %s, not %q", localOperatorSubject, g.identity.Subject)
		}
		if g.method != methodPassword && g.method != methodSetup {
			return fmt.Errorf("method %q cannot mint a local session", g.method)
		}
		if g.generation == nil {
			return errors.New("a local session needs the credential generation that revokes it")
		}
	case sourceOIDC:
		if g.identity.Subject == "" {
			return errors.New("an OIDC session needs a subject")
		}
		if g.method != methodOIDC {
			return fmt.Errorf("method %q cannot mint an OIDC session", g.method)
		}
		if g.generation != nil {
			return errors.New("an OIDC session is not bound to the local credential generation")
		}
	default:
		return fmt.Errorf("unknown session source %q", g.identity.Source)
	}
	// The scope ScopeFor will grant on every request. An OIDC identity
	// reaching here has just passed the allowlist.
	probe := g.identity
	probe.allowed = g.identity.Source == sourceOIDC
	if !sameScope(g.scope, ScopeFor(probe)) {
		return fmt.Errorf("requested scope %+v differs from the scope of the identity", g.scope)
	}
	return nil
}

// auditAttrs is the "authentication event" line of each method, exactly as
// each site wrote it before ADR-0035 unified them.
func (g sessionGrant) auditAttrs(ip string) []any {
	switch g.method {
	case methodSetup:
		return []any{"event", "local_setup_completed", "kind", string(g.setupKind), "subject", g.identity.Subject, "ip", ip}
	case methodPassword:
		return []any{"event", "auth_login_success", "method", sourceLocal, "subject", g.identity.Subject, "ip", ip}
	default:
		return []any{"event", "auth_login_success", "method", g.method, "subject", g.identity.Subject, "ip", ip}
	}
}

func sameScope(a, b HostScope) bool {
	if a.AllHosts != b.AllHosts || len(a.Hosts) != len(b.Hosts) {
		return false
	}
	for host, capabilities := range a.Hosts {
		if other, ok := b.Hosts[host]; !ok || other != capabilities {
			return false
		}
	}
	return true
}
