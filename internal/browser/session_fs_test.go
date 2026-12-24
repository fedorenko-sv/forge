package browser

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSafeNameTable(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"hero", "hero"},
		{"hero.png", "hero.png"},
		{"../../etc/passwd", "passwd"}, // directories stripped entirely
		{`..\..\Windows\system.ini`, "system.ini"},
		{"/absolute/path/x", "x"},
		{"a b/shot 1", "shot_1"}, // last segment, spaces to _
		{".hidden", "hidden"},    // leading dot never survives
		{"...", "shot"},          // dots-only collapses to default
		{"..", "shot"},
		{".", "shot"},
		{"", "shot"},
		{"!!!", "shot"}, // nothing safe in the name
		{"shot@2x.png", "shot_2x.png"},
		{"a..b", "a._b"},   // dot runs never survive
		{"снимок", "shot"}, // non-ASCII replaced wholesale
		{"ok--name__1", "ok--name__1"},
		{strings.Repeat("n", 300), strings.Repeat("n", 80)},
		{"payload\x00.png", "payload_.png"},
		{"CON", "CON"}, // reserved-ish but safe charset; jail is about paths
	}
	for _, c := range cases {
		if got := SafeName(c.in); got != c.want {
			t.Errorf("SafeName(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSafeNameNeverEscapesOrEmpties(t *testing.T) {
	for _, in := range []string{"../..", "..\\..\\", "/", "\\", "....", "-", "_", ".", "a/../b"} {
		got := SafeName(in)
		if got == "" || got == "." || got == ".." ||
			strings.ContainsAny(got, `/\`) || strings.HasPrefix(got, ".") {
			t.Errorf("SafeName(%q) = %q is unsafe", in, got)
		}
	}
}

func TestWriteScreenshotJailKeepsFilesInsideRunDir(t *testing.T) {
	root := t.TempDir()
	runID := "forge-run-01"
	names := []string{
		"../../../../etc/passwd",
		"..\\..\\..\\evil.png",
		"../qa-escape",
		"deep/nested/../../name",
		".",
		"..",
		"",
		".evil",
		"good_shot",
		"файл",
	}
	seen := map[string]bool{}
	for _, n := range names {
		ref, err := WriteScreenshot(root, runID, n, []byte("PNGDATA-"+n))
		if err != nil {
			t.Fatalf("WriteScreenshot(%q): %v", n, err)
		}
		if !strings.HasPrefix(ref.RelPath, runID+"/qa/") || strings.Contains(ref.RelPath, "..") {
			t.Fatalf("RelPath %q escapes the run qa dir", ref.RelPath)
		}
		if ref.Kind != "screenshot" || ref.MimeType != "image/png" {
			t.Fatalf("FileRef kind/mime wrong: %+v", ref)
		}
		seen[ref.RelPath] = true
	}
	// Names that sanitize to the same base name replace each other (re-shoot
	// semantics), so the tree holds exactly the distinct safe names.
	wantFiles := len(seen)

	// The whole workspace tree must contain ONLY <run>/qa/*.png files.
	fileCount := 0
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return err
		}
		fileCount++
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		rel = filepath.ToSlash(rel)
		if !strings.HasPrefix(rel, runID+"/qa/") || !strings.HasSuffix(rel, ".png") {
			t.Errorf("file outside the jail: %s", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if fileCount != wantFiles {
		t.Fatalf("expected %d files, found %d", wantFiles, fileCount)
	}
}

func TestWriteScreenshotRefMatchesFile(t *testing.T) {
	root := t.TempDir()
	data := []byte("\x89PNG\r\n\x1a\n fake screenshot bytes")
	ref, err := WriteScreenshot(root, "run-1", "01-home", data)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(data)
	if ref.SHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("sha256 mismatch: %s", ref.SHA256)
	}
	if ref.Size != int64(len(data)) {
		t.Fatalf("size mismatch: %d", ref.Size)
	}
	onDisk, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ref.RelPath)))
	if err != nil {
		t.Fatal(err)
	}
	if string(onDisk) != string(data) {
		t.Fatal("file content differs from input bytes")
	}
	// Re-shoot under the same name replaces atomically; no temp litter.
	ref2, err := WriteScreenshot(root, "run-1", "01-home", append(data, '!'))
	if err != nil {
		t.Fatal(err)
	}
	if ref2.RelPath != ref.RelPath {
		t.Fatalf("same name must map to same path: %s vs %s", ref2.RelPath, ref.RelPath)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "run-1", "qa"))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-shot-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
	if len(entries) != 1 {
		t.Fatalf("expected 1 file, got %d", len(entries))
	}
}

func TestWriteScreenshotRejectsUnsafeRunID(t *testing.T) {
	root := t.TempDir()
	for _, bad := range []string{"", "..", "../x", "a/b", `a\b`} {
		if _, err := WriteScreenshot(root, bad, "x", []byte("d")); !errors.Is(err, ErrInvalidSessionID) {
			t.Errorf("WriteScreenshot with run id %q: err=%v, want ErrInvalidSessionID", bad, err)
		}
	}
}

func TestQADirLayout(t *testing.T) {
	dir, err := QADir("/ws", "run-9")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := filepath.ToSlash(dir), "/ws/run-9/qa"; got != want {
		t.Fatalf("QADir = %q, want %q", got, want)
	}
}
