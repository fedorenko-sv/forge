package browser

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// maxNameLen bounds sanitized artifact base names.
const maxNameLen = 80

// SafeName maps an arbitrary client-supplied name to a safe file base name
// (no extension). This is the path jail for artifact names: directory
// separators, "..", control characters and everything outside
// [A-Za-z0-9._-] never survive, so a name can never escape its run directory.
// The result is never empty and never starts with '.'.
func SafeName(name string) string {
	// Keep only the last path segment of any (back)slash-separated input.
	base := name
	if i := strings.LastIndexAny(base, `/\`); i >= 0 {
		base = base[i+1:]
	}
	var b strings.Builder
	b.Grow(len(base))
	for _, r := range base {
		safe := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '-' || r == '_'
		if !safe {
			r = '_'
		}
		if r == '.' {
			// No leading dot and no dot runs: kills ".hidden", "..", "./x",
			// "../x" and any reduction to "." or ".." after trimming.
			if b.Len() == 0 {
				r = '_'
			} else if dotBefore(b.String(), b.Len()) {
				r = '_'
			}
		}
		b.WriteRune(r)
	}
	out := strings.Trim(b.String(), "._-")
	if len(out) > maxNameLen {
		out = strings.Trim(out[:maxNameLen], "._-")
	}
	if out == "" {
		return "shot"
	}
	return out
}

// dotBefore reports whether the last written rune is a dot.
func dotBefore(s string, n int) bool { return n > 0 && s[n-1] == '.' }

// QADir returns the screenshot directory for a run: <root>/<run_id>/qa.
// It fails closed on unsafe run ids (the session key is part of the path).
func QADir(root, runID string) (string, error) {
	if err := ValidateSessionID(runID); err != nil {
		return "", err
	}
	return filepath.Join(root, runID, "qa"), nil
}

// WriteScreenshot atomically writes PNG bytes into <root>/<runID>/qa/ under a
// sanitized file name and returns the FileRef (rel path is relative to root,
// kind/mime fixed for screenshots). Existing names are replaced (re-QA rounds
// re-shoot the same state names). B never enters a Temporal payload (B1).
func WriteScreenshot(root, runID, name string, data []byte) (domain.FileRef, error) {
	dir, err := QADir(root, runID)
	if err != nil {
		return domain.FileRef{}, err
	}
	// Defense in depth: the joined dir must stay strictly under root.
	if !isUnder(dir, root) {
		return domain.FileRef{}, fmt.Errorf("browser: path jail: %q escapes workspace root %q", dir, root)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return domain.FileRef{}, fmt.Errorf("browser: mkdir qa dir: %w", err)
	}
	fileName := SafeName(name) + ".png"
	final := filepath.Join(dir, fileName)
	if !isUnder(final, dir) {
		return domain.FileRef{}, fmt.Errorf("browser: path jail: %q escapes %q", final, dir)
	}

	// Write to a unique temp file, then rename onto the target: readers never
	// observe a half-written PNG (os.Rename replaces the destination on both
	// POSIX and Windows).
	tmp, err := os.CreateTemp(dir, ".tmp-shot-*")
	if err != nil {
		return domain.FileRef{}, fmt.Errorf("browser: create temp screenshot: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = tmp.Close(); _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return domain.FileRef{}, fmt.Errorf("browser: write screenshot: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return domain.FileRef{}, fmt.Errorf("browser: sync screenshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return domain.FileRef{}, fmt.Errorf("browser: close screenshot: %w", err)
	}
	if err := os.Rename(tmpName, final); err != nil {
		_ = os.Remove(tmpName)
		return domain.FileRef{}, fmt.Errorf("browser: rename screenshot: %w", err)
	}

	sum := sha256.Sum256(data)
	return domain.FileRef{
		RelPath:  filepath.ToSlash(filepath.Join(runID, "qa", fileName)),
		Kind:     "screenshot",
		SHA256:   hex.EncodeToString(sum[:]),
		Size:     int64(len(data)),
		MimeType: "image/png",
	}, nil
}

// isUnder reports whether path p resolves inside directory root.
func isUnder(p, root string) bool {
	absP, err1 := filepath.Abs(p)
	absRoot, err2 := filepath.Abs(root)
	if err1 != nil || err2 != nil {
		return false
	}
	return strings.HasPrefix(absP, absRoot+string(filepath.Separator))
}
