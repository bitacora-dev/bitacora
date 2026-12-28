// Package agentkit serves the Linux agent kit that the hub image carries
// (ADR-0032): the installer, the archive with the agent, its helpers and
// their units, and the archive's checksum.
//
// The hub only reads these files and writes them to the response. It never
// executes, unpacks or rewrites them (ADR-0012): they are built in a separate
// stage of the image build, from the same commit as the hub, and copied in as
// plain files.
package agentkit

import (
	"net/http"
	"os"
	"path/filepath"
)

// The three routes ADR-0032 fixes. They are exact paths: there is no prefix
// or directory listing behind /v1/agent/, so nothing else that happens to sit
// in the kit directory can ever be served.
const (
	InstallerPath = "/v1/agent/install.sh"
	ArchivePath   = "/v1/agent/linux-amd64.tar.gz"
	ChecksumPath  = "/v1/agent/linux-amd64.tar.gz.sha256"
)

// DefaultDir is where the hub image places the kit. A hub built or run any
// other way has no kit there, and then every route answers 404.
const DefaultDir = "/usr/share/bitacora/agent-kit"

type kitFile struct {
	route       string
	name        string
	contentType string
}

// files maps each route to the one file it serves. The installer and the
// checksum are served as text/plain so that a browser displays them instead
// of downloading them: reading the installer before piping it into a root
// shell is exactly what an operator should be able to do.
var files = []kitFile{
	{route: InstallerPath, name: "install.sh", contentType: "text/plain; charset=utf-8"},
	{route: ArchivePath, name: "linux-amd64.tar.gz", contentType: "application/gzip"},
	{route: ChecksumPath, name: "linux-amd64.tar.gz.sha256", contentType: "text/plain; charset=utf-8"},
}

// Routes returns the exact paths the kit is served on.
func Routes() []string {
	routes := make([]string, 0, len(files))
	for _, f := range files {
		routes = append(routes, f.route)
	}
	return routes
}

// Kit is the directory holding the three kit files. The zero value has no
// directory and is never available.
type Kit struct {
	Dir string
}

// Available reports whether every kit file is present as a regular file.
// It is all or nothing on purpose: an installer without its archive, or an
// archive without the checksum the installer verifies it against, is a kit
// that cannot install anything, so none of it is served.
func (k Kit) Available() bool {
	if k.Dir == "" {
		return false
	}
	for _, f := range files {
		info, err := os.Stat(filepath.Join(k.Dir, f.name))
		if err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// Handler serves the three kit routes, unauthenticated: they carry public
// code and no secret (ADR-0032). Any other path answers 404. The per-IP
// budget in front of them lives in websecurity, which resolves the real
// client address behind a trusted proxy.
func (k Kit) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		file, ok := lookup(r.URL.Path)
		if !ok {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !k.Available() {
			http.NotFound(w, r)
			return
		}
		f, err := os.Open(filepath.Join(k.Dir, file.name))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		// Set before ServeContent so it does not sniff the body. ServeContent
		// sets Content-Length from the file size.
		w.Header().Set("Content-Type", file.contentType)
		http.ServeContent(w, r, file.name, info.ModTime(), f)
	})
}

func lookup(path string) (kitFile, bool) {
	for _, f := range files {
		if f.route == path {
			return f, true
		}
	}
	return kitFile{}, false
}
