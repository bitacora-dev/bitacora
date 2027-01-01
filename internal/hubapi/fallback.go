package hubapi

import (
	"net/http"
	"strings"
)

// apiPrefix is the namespace of the JSON API. Nothing under it is a page.
const apiPrefix = "/v1/"

// probeMethods are the methods tried when telling a wrong method on a known
// route apart from an unknown path. HEAD is listed because a GET route serves
// it too.
var probeMethods = []string{
	http.MethodGet,
	http.MethodHead,
	http.MethodPost,
	http.MethodPut,
	http.MethodPatch,
	http.MethodDelete,
}

// fallback answers every request no other pattern of mux claims. Under /v1/
// that is always an API error, never the panel: a client that mistypes an API
// URL (the agent installer piped into bash, for one) must see a 404, not a
// sign-in redirect or the dashboard's HTML. Everything else is the panel, as
// before.
func (s *Server) fallback(mux *http.ServeMux) http.Handler {
	panel := http.NotFoundHandler()
	if s.WebUI != nil {
		// The UI is the surface ADR-0019 calls out: reaching the origin
		// directly used to be enough to receive it. With OIDC configured it
		// now needs a session of its own.
		panel = s.requireHuman(http.FileServer(http.FS(s.WebUI)))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, apiPrefix) {
			panel.ServeHTTP(w, r)
			return
		}
		if allow := allowedMethods(mux, r); len(allow) > 0 {
			w.Header().Set("Allow", strings.Join(allow, ", "))
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		writeJSONError(w, http.StatusNotFound, "not found")
	})
}

// isUnknownAPIPath reports whether r is under /v1/ and no route of mux serves
// its path with any method. It answers from the route table alone and runs no
// handler, so it is safe to consult before authentication.
func isUnknownAPIPath(mux *http.ServeMux, r *http.Request) bool {
	if !strings.HasPrefix(r.URL.Path, apiPrefix) {
		return false
	}
	if _, pattern := mux.Handler(r); pattern != "/" {
		return false
	}
	return len(allowedMethods(mux, r)) == 0
}

// allowedMethods lists the methods some registered route of mux, other than
// the "/" fallback, accepts for r's path. Go's ServeMux would answer 405 by
// itself, but only when no pattern matches at all, and "/" matches everything.
func allowedMethods(mux *http.ServeMux, r *http.Request) []string {
	var allow []string
	for _, method := range probeMethods {
		if method == r.Method {
			continue
		}
		probe := &http.Request{Method: method, URL: r.URL, Host: r.Host, Header: http.Header{}}
		if _, pattern := mux.Handler(probe); pattern != "" && pattern != "/" {
			allow = append(allow, method)
		}
	}
	return allow
}
