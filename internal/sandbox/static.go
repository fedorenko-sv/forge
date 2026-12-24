package sandbox

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
)

// StaticServer serves run artifacts over HTTP, jailed to a workspace root.
//
// URL contract: GET /<run_id>/<rel> serves <root>/<run_id>/artifact/<rel>
// (empty rel → index.html). One server per process per listen address —
// singleton via EnsureStaticServer, lazily started by the first Deploy
// activity (cmd/worker/main.go is frozen, so nothing starts it at boot).
type StaticServer struct {
	root string
	ln   net.Listener
	srv  *http.Server

	mu      sync.Mutex
	stopped bool
}

var (
	staticMu      sync.Mutex
	staticServers = map[string]*StaticServer{}
)

// EnsureStaticServer returns the running static server for addr, starting one
// on first call (idempotent for repeated Deploys and re-deploys). addr is the
// listen address, e.g. ":8095" or "127.0.0.1:0" (tests). root is the
// workspace root; only <root>/<run_id>/artifact/** is ever readable.
func EnsureStaticServer(addr, root string) (*StaticServer, error) {
	staticMu.Lock()
	defer staticMu.Unlock()
	if s, ok := staticServers[addr]; ok {
		s.mu.Lock()
		alive := !s.stopped
		s.mu.Unlock()
		if alive {
			return s, nil
		}
		delete(staticServers, addr)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("sandbox: static server listen %s: %w", addr, err)
	}
	s := &StaticServer{root: root, ln: ln}
	s.srv = &http.Server{Handler: s}
	staticServers[addr] = s
	go func() {
		_ = s.srv.Serve(ln) // Serve returns on Shutdown/Close.
	}()
	return s, nil
}

// Addr returns the actual listening address (resolved for ":0" ports).
func (s *StaticServer) Addr() string { return s.ln.Addr().String() }

// BaseHostPort returns the address as a URL host[:port] for localhost clients.
func (s *StaticServer) BaseHostPort() string {
	host, port, err := net.SplitHostPort(s.ln.Addr().String())
	if err != nil {
		return s.ln.Addr().String()
	}
	if host == "" || host == "::" || host == "0.0.0.0" || host == "[::]" {
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}

// Shutdown stops the server and deregisters the singleton.
func (s *StaticServer) Shutdown(ctx context.Context) error {
	staticMu.Lock()
	defer staticMu.Unlock()
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil
	}
	s.stopped = true
	s.mu.Unlock()
	for k, v := range staticServers {
		if v == s {
			delete(staticServers, k)
		}
	}
	return s.srv.Shutdown(ctx)
}

// ServeHTTP implements the jailed router: /<run_id>/<rel> →
// <root>/<run_id>/artifact/<rel>. Anything that escapes the run's artifact
// directory is rejected before touching the disk.
func (s *StaticServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	runID, rel, ok := splitRunPath(r.URL.Path)
	if !ok {
		http.NotFound(w, r)
		return
	}
	target, err := s.jailedPath(runID, rel)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	s.serveFile(w, r, target)
}

// serveFile streams a jailed regular file. It deliberately avoids
// http.ServeFile: ServeFile 301-redirects any request whose last segment is
// literally "index.html", and the DoD requires a bare 200 on
// /<run_id>/index.html (QA tooling and curl checks must not rely on
// redirect-following). ServeContent keeps Range + sniffing semantics.
func (s *StaticServer) serveFile(w http.ResponseWriter, r *http.Request, target string) {
	info, err := os.Stat(target)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	if info.IsDir() { // subdirectory: serve its index.html, else 404
		sub := filepath.Join(target, "index.html")
		sinfo, serr := os.Stat(sub)
		if serr != nil || sinfo.IsDir() {
			http.NotFound(w, r)
			return
		}
		target, info = sub, sinfo
	}
	f, err := os.Open(target)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	http.ServeContent(w, r, filepath.Base(target), info.ModTime(), f)
}

// splitRunPath decodes and cleans the request path, then splits it into the
// run id and the artifact-relative path. Returns ok=false for anything that
// does not start with exactly one safe run-id segment. path.Clean after URL
// decoding neutralises "/..%2f.." style tricks; the jail check in
// jailedPath is the second line of defense.
func splitRunPath(urlPath string) (runID, rel string, ok bool) {
	decoded, err := url.PathUnescape(urlPath)
	if err != nil {
		return "", "", false
	}
	clean := path.Clean("/" + decoded)
	trimmed := strings.TrimPrefix(clean, "/")
	if trimmed == "" || trimmed == "." {
		return "", "", false
	}
	runID, rel, _ = strings.Cut(trimmed, "/")
	if runID == ".." || runID == "." {
		return "", "", false
	}
	if SafeRunID(runID) != nil {
		return "", "", false
	}
	if rel == "" {
		rel = "index.html"
	}
	return runID, rel, true
}

// jailedPath resolves rel inside <root>/<runID>/artifact and proves the result
// stays inside the run directory before it can be served.
func (s *StaticServer) jailedPath(runID, rel string) (string, error) {
	runDir, err := (&Workspace{root: s.root}).RunDir(runID) // validates runID again
	if err != nil {
		return "", err
	}
	artRoot := filepath.Join(runDir, "artifact")
	rel = path.Clean("/" + filepath.ToSlash(strings.ReplaceAll(rel, "\\", "/")))
	target := filepath.Join(artRoot, filepath.FromSlash(rel))
	prefix := artRoot + string(filepath.Separator)
	if !strings.HasPrefix(target, prefix) && target != artRoot {
		return "", fmt.Errorf("sandbox: path escapes artifact jail: %q", rel)
	}
	return target, nil
}
