// Package sandbox isolates codegen and deploy side effects for WP-5:
// per-run workspaces on disk, coding-agent runners (real Codex CLI in Docker
// or a deterministic fake), and the jailed static file server that serves
// generated artifacts. Nothing here knows about Temporal; heartbeat plumbing
// lives in internal/activities.
package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// Workspace lays out one directory per run under a shared root:
//
//	<root>/<run_id>/artifact/   static HTML/CSS/JS bundle (scaffold copy + edits)
//	<root>/<run_id>/logs/       runner logs (codex stdout/stderr)
//	<root>/<run_id>/.codex/     per-run Codex CLI config (mounted into container)
//
// domain.FileRef.RelPath values are always relative to <root>/<run_id>/.
type Workspace struct {
	root        string // absolute workspace root (WORKSPACE_ROOT)
	scaffoldDir string // absolute template dir, e.g. <repo>/scaffold/landing
}

// NewWorkspace builds a workspace over an existing scaffold template dir.
func NewWorkspace(root, scaffoldDir string) *Workspace {
	return &Workspace{root: root, scaffoldDir: scaffoldDir}
}

// Root returns the workspace root directory.
func (w *Workspace) Root() string { return w.root }

// ScaffoldDir returns the scaffold template directory.
func (w *Workspace) ScaffoldDir() string { return w.scaffoldDir }

// safeRunID matches Temporal workflow ids we accept as single path segments.
// Anything else ("..", separators, drive letters, empty) is rejected — this is
// the first line of the path jail used by both the workspace and the server.
var safeRunID = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// SafeRunID validates runID as one safe path element.
func SafeRunID(runID string) error {
	if !safeRunID.MatchString(runID) {
		return fmt.Errorf("sandbox: unsafe run id %q", runID)
	}
	return nil
}

// RunDir returns <root>/<run_id>/ after validating the id.
func (w *Workspace) RunDir(runID string) (string, error) {
	if err := SafeRunID(runID); err != nil {
		return "", err
	}
	return filepath.Join(w.root, runID), nil
}

// ArtifactDir returns <root>/<run_id>/artifact.
func (w *Workspace) ArtifactDir(runID string) (string, error) {
	runDir, err := w.RunDir(runID)
	if err != nil {
		return "", err
	}
	return filepath.Join(runDir, "artifact"), nil
}

// Prepare creates the run directory and (re)creates artifact/ as a fresh copy
// of the scaffold. Idempotent: regeneration wipes the previous artifact copy
// first, so a retried activity starts from the template, never from a half
// state (design: workspace survives worker kill, regeneration overwrites).
func (w *Workspace) Prepare(runID string) (string, error) {
	runDir, err := w.RunDir(runID)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(w.scaffoldDir)
	if err != nil || !info.IsDir() {
		return "", fmt.Errorf("sandbox: scaffold dir %q: %w", w.scaffoldDir, err)
	}
	if err := os.MkdirAll(filepath.Join(runDir, "logs"), 0o755); err != nil {
		return "", err
	}
	artDir := filepath.Join(runDir, "artifact")
	if err := os.RemoveAll(artDir); err != nil {
		return "", fmt.Errorf("sandbox: wipe artifact dir: %w", err)
	}
	if err := CopyTree(w.scaffoldDir, artDir); err != nil {
		return "", fmt.Errorf("sandbox: copy scaffold: %w", err)
	}
	return artDir, nil
}

// CopyTree recursively copies a plain file tree (regular files + dirs only;
// symlinks and other special entries are refused to keep the jail honest).
func CopyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir():
			return os.MkdirAll(target, 0o755)
		case d.Type().IsRegular():
			return copyFile(p, target)
		default:
			return fmt.Errorf("sandbox: refusing to copy non-regular entry %q", rel)
		}
	})
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	// Write to temp + rename: a crash mid-copy never leaves a truncated file.
	tmp := dst + ".tmp"
	out, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dst)
}

// CountFiles counts regular files under dir (0 if missing) — heartbeat
// progress signal, cheap enough for a 12 s ticker over small trees.
func CountFiles(dir string) int {
	n := 0
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && d != nil && d.Type().IsRegular() {
			n++
		}
		return nil
	})
	return n
}

// ListFiles returns regular files under dir as slash-separated paths relative
// to dir, sorted — deterministic across platforms and runs.
func ListFiles(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, rerr := filepath.Rel(dir, p)
			if rerr != nil {
				return rerr
			}
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(out)
	return out, nil
}

// FileRef builds a domain.FileRef for a regular file located at rel under base
// (rel is slash-separated and becomes the ref's RelPath verbatim). base is
// typically the run workspace directory, making RelPath workspace-relative as
// the domain contract requires.
func FileRef(base, rel string) (domain.FileRef, error) {
	rel = path.Clean("/" + filepath.ToSlash(rel))[1:]
	abs := filepath.Join(base, filepath.FromSlash(rel))
	info, err := os.Stat(abs)
	if err != nil {
		return domain.FileRef{}, fmt.Errorf("sandbox: stat %q: %w", rel, err)
	}
	if !info.Mode().IsRegular() {
		return domain.FileRef{}, fmt.Errorf("sandbox: %q is not a regular file", rel)
	}
	sum, size, err := hashFile(abs)
	if err != nil {
		return domain.FileRef{}, err
	}
	return domain.FileRef{
		RelPath:  rel,
		Kind:     "file",
		SHA256:   sum,
		Size:     size,
		MimeType: mimeType(rel),
	}, nil
}

// DirRef builds an aggregate domain.FileRef (kind "artifact-dir") for a
// directory tree: SHA256 over the sorted "rel sha256 size" manifest of all
// contained files; Size is the sum of file sizes. Deterministic.
func DirRef(base, relDir string) (domain.FileRef, error) {
	relDir = path.Clean("/" + filepath.ToSlash(relDir))[1:]
	absDir := filepath.Join(base, filepath.FromSlash(relDir))
	files, err := ListFiles(absDir)
	if err != nil {
		return domain.FileRef{}, fmt.Errorf("sandbox: list %q: %w", relDir, err)
	}
	h := sha256.New()
	var total int64
	for _, f := range files {
		sum, size, err := hashFile(filepath.Join(absDir, filepath.FromSlash(f)))
		if err != nil {
			return domain.FileRef{}, err
		}
		fmt.Fprintf(h, "%s %s %d\n", f, sum, size)
		total += size
	}
	return domain.FileRef{
		RelPath: relDir,
		Kind:    "artifact-dir",
		SHA256:  hex.EncodeToString(h.Sum(nil)),
		Size:    total,
	}, nil
}

func hashFile(abs string) (sha256Hex string, size int64, err error) {
	f, err := os.Open(abs)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

var mimeByExt = map[string]string{
	".html":  "text/html",
	".htm":   "text/html",
	".css":   "text/css",
	".js":    "text/javascript",
	".mjs":   "text/javascript",
	".json":  "application/json",
	".txt":   "text/plain",
	".log":   "text/plain",
	".md":    "text/markdown",
	".svg":   "image/svg+xml",
	".png":   "image/png",
	".jpg":   "image/jpeg",
	".jpeg":  "image/jpeg",
	".gif":   "image/gif",
	".webp":  "image/webp",
	".ico":   "image/x-icon",
	".woff2": "font/woff2",
}

func mimeType(rel string) string {
	if m, ok := mimeByExt[strings.ToLower(filepath.Ext(rel))]; ok {
		return m
	}
	return "application/octet-stream"
}

// DefaultScaffoldDir resolves the scaffold template directory:
// FORGE_SCAFFOLD_DIR if set, otherwise "scaffold/landing" looked for in the
// current directory and up to 4 levels up (covers running the worker from a
// subdirectory of the repo). Returns "" when nothing is found; the caller
// must fail loudly. config.Config is frozen, so this env knob lives here.
func DefaultScaffoldDir() string {
	if v := os.Getenv("FORGE_SCAFFOLD_DIR"); v != "" {
		return v
	}
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for i := 0; i < 5 && dir != ""; i++ {
		cand := filepath.Join(dir, "scaffold", "landing")
		if info, err := os.Stat(cand); err == nil && info.IsDir() {
			return cand
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}
