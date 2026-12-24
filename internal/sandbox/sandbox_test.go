package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// newTestWorkspace builds root=<tmp>/ws + scaffold=<tmp>/scaffold with a tiny
// landing template and returns a Workspace over them.
func newTestWorkspace(t *testing.T) (*Workspace, string) {
	t.Helper()
	tmp := t.TempDir()
	scaffold := filepath.Join(tmp, "scaffold")
	mustMkdir(t, filepath.Join(scaffold, "assets"))
	mustWrite(t, filepath.Join(scaffold, "index.html"),
		"<!doctype html><h1>"+PlaceholderBrand+"</h1>")
	mustWrite(t, filepath.Join(scaffold, "styles.css"), "body{margin:0}")
	mustWrite(t, filepath.Join(scaffold, "assets", "app.js"), "console.log(1)")
	ws := NewWorkspace(filepath.Join(tmp, "ws"), scaffold)
	return ws, tmp
}

func mustMkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	mustMkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// --- prepare-copy -----------------------------------------------------------

func TestPrepareCopiesScaffold(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	artDir, err := ws.Prepare("run-1")
	if err != nil {
		t.Fatal(err)
	}
	files, err := ListFiles(artDir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"assets/app.js", "index.html", "styles.css"}
	if fmt.Sprint(files) != fmt.Sprint(want) {
		t.Fatalf("prepared files = %v, want %v", files, want)
	}
	data, err := os.ReadFile(filepath.Join(artDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), PlaceholderBrand) {
		t.Fatalf("index.html not copied verbatim: %q", data)
	}
	// logs/ pre-created for the runner.
	if _, err := os.Stat(filepath.Join(ws.Root(), "run-1", "logs")); err != nil {
		t.Fatalf("logs dir: %v", err)
	}
}

func TestPrepareOverwritesOnRegeneration(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	artDir, err := ws.Prepare("run-2")
	if err != nil {
		t.Fatal(err)
	}
	// A previous codegen round left junk + edited a file.
	mustWrite(t, filepath.Join(artDir, "junk.txt"), "stale")
	mustWrite(t, filepath.Join(artDir, "index.html"), "EDITED")

	if _, err := ws.Prepare("run-2"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(artDir, "junk.txt")); !os.IsNotExist(err) {
		t.Fatalf("stale file survived regeneration: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(artDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "EDITED") {
		t.Fatalf("regeneration did not reset artifact to scaffold: %q", data)
	}
}

func TestPrepareRejectsUnsafeRunID(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	for _, bad := range []string{"", "..", ".", "a/b", `a\b`, "../escape", "run:1", "C:/x", ".hidden", "-flag"} {
		if _, err := ws.Prepare(bad); err == nil {
			t.Errorf("Prepare(%q): expected rejection", bad)
		}
	}
}

// --- sha256 / FileRef -------------------------------------------------------

func TestFileRefSHA256Correctness(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	if _, err := ws.Prepare("run-hash"); err != nil {
		t.Fatal(err)
	}
	content := "<!doctype html><h1>" + PlaceholderBrand + "</h1>"
	ref, err := FileRef(filepath.Join(ws.Root(), "run-hash"), "artifact/index.html")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(content))
	if got, want := ref.SHA256, hex.EncodeToString(sum[:]); got != want {
		t.Errorf("sha256 = %s, want %s", got, want)
	}
	if ref.Size != int64(len(content)) {
		t.Errorf("size = %d, want %d", ref.Size, len(content))
	}
	if ref.MimeType != "text/html" {
		t.Errorf("mime = %q, want text/html", ref.MimeType)
	}
	if ref.RelPath != "artifact/index.html" {
		t.Errorf("rel_path = %q", ref.RelPath)
	}
	if err := ref.Validate(); err != nil {
		t.Errorf("domain validation: %v", err)
	}
}

func TestFileRefEscapesRejected(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	if _, err := ws.Prepare("run-jail"); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(ws.Root(), "run-jail")
	// RelPath is cleaned against the run dir and must be an existing regular
	// file inside it; anything else fails.
	if _, err := FileRef(base, "artifact"); err == nil {
		t.Error("FileRef on a directory should fail")
	}
	if _, err := FileRef(base, "artifact/nope.html"); err == nil {
		t.Error("FileRef on a missing file should fail")
	}
}

func TestDirRefDeterministic(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	if _, err := ws.Prepare("run-dir"); err != nil {
		t.Fatal(err)
	}
	base := filepath.Join(ws.Root(), "run-dir")
	a, err := DirRef(base, "artifact")
	if err != nil {
		t.Fatal(err)
	}
	b, err := DirRef(base, "artifact")
	if err != nil {
		t.Fatal(err)
	}
	if a.SHA256 != b.SHA256 {
		t.Error("DirRef not deterministic")
	}
	if a.Kind != "artifact-dir" || a.Size == 0 {
		t.Errorf("DirRef = %+v", a)
	}
	// Content change must move the hash.
	mustWrite(t, filepath.Join(base, "artifact", "extra.txt"), "x")
	c, err := DirRef(base, "artifact")
	if err != nil {
		t.Fatal(err)
	}
	if c.SHA256 == a.SHA256 {
		t.Error("DirRef hash unchanged after content change")
	}
}

// --- fake runner ------------------------------------------------------------

func TestFakeRunnerEditsScaffold(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	artDir, err := ws.Prepare("run-fake")
	if err != nil {
		t.Fatal(err)
	}
	r := NewFakeRunner()
	res, err := r.Run(context.Background(), RunRequest{
		RunID: "run-fake", RunDir: filepath.Join(ws.Root(), "run-fake"),
		ArtifactDir: artDir, Brief: "Лендинг для кофейни «Пар»", SpecSummary: "Одностраничник кофейни",
	})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(artDir, "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "<h1>"+PlaceholderBrand+"</h1>") {
		t.Error("fake runner did not replace the brand placeholder")
	}
	if !strings.Contains(string(data), "кофейни «Пар»") {
		t.Errorf("brand from brief not injected: %q", data)
	}
	raw, err := os.ReadFile(filepath.Join(artDir, "forge-changes.json"))
	if err != nil {
		t.Fatal(err)
	}
	var manifest map[string]any
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatalf("manifest not valid JSON: %v", err)
	}
	if manifest["generator"] != "fake" || manifest["run_id"] != "run-fake" {
		t.Errorf("manifest = %v", manifest)
	}
	if len(res.ChangedFiles) != 2 {
		t.Errorf("changed = %v", res.ChangedFiles)
	}
}

func TestFakeRunnerDeterministic(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	req := RunRequest{RunID: "r", Brief: "Кофейня Пар", SpecSummary: "s"}
	art1, _ := ws.Prepare("r1")
	art2, _ := ws.Prepare("r2")
	req.ArtifactDir = art1
	if _, err := NewFakeRunner().Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	req.ArtifactDir = art2
	if _, err := NewFakeRunner().Run(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	h1, err := DirRef(art1, ".")
	if err != nil {
		t.Fatal(err)
	}
	h2, err := DirRef(art2, ".")
	if err != nil {
		t.Fatal(err)
	}
	if h1.SHA256 != h2.SHA256 {
		t.Error("fake runner output differs for identical input")
	}
}

func TestFakeRunnerHonoursContextCancel(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	artDir, _ := ws.Prepare("r-cancel")
	r := NewFakeRunner()
	r.Delay = 2 * time.Second // slow fake work
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := r.Run(ctx, RunRequest{RunID: "r-cancel", ArtifactDir: artDir})
	if err == nil {
		t.Fatal("expected ctx error")
	}
	if time.Since(start) > 1*time.Second {
		t.Errorf("cancel not honoured promptly (%v)", time.Since(start))
	}
}

// --- prompt -----------------------------------------------------------------

func TestBuildPromptContent(t *testing.T) {
	p := BuildPrompt(RunRequest{Brief: "кофейня", SpecSummary: "лендинг", Feedback: "битая форма"})
	for _, want := range []string{"static HTML/CSS/JS", "contact-form", "Russian", "кофейня", "лендинг", "битая форма"} {
		if !strings.Contains(p, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
	p2 := BuildPrompt(RunRequest{Brief: "b", SpecSummary: "s"})
	if strings.Contains(p2, "Fix this feedback") {
		t.Error("empty feedback must not render a feedback section")
	}
}

func TestCodexConfigTOMLNoSecret(t *testing.T) {
	toml := codexConfigTOML(CodexConfig{LLMBaseURL: "http://gw:8999/v1", LLMModel: "m", LLMAPIKey: "***"})
	for _, want := range []string{`base_url = "http://gw:8999/v1"`, `env_key = "OPENAI_API_KEY"`, `model = "m"`} {
		if !strings.Contains(toml, want) {
			t.Errorf("config.toml missing %q:\n%s", want, toml)
		}
	}
	if strings.Contains(toml, "sk-secret") {
		t.Error("API key must never be written into config.toml (env-file only)")
	}
}

// --- heartbeat driver (B2) ----------------------------------------------------

func TestRunWithHeartbeats(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	artDir, _ := ws.Prepare("r-hb")
	var beats []any
	res, err := RunWithHeartbeats(context.Background(), 40*time.Millisecond, artDir,
		func(d any) { beats = append(beats, d) },
		func(ctx context.Context) (RunResult, error) {
			r := NewFakeRunner()
			r.Delay = 100 * time.Millisecond / 4
			return r.Run(ctx, RunRequest{RunID: "r-hb", ArtifactDir: artDir})
		})
	if err != nil {
		t.Fatal(err)
	}
	if res.RunnerName != "fake" {
		t.Errorf("res = %+v", res)
	}
	if len(beats) < 2 {
		t.Fatalf("expected >= 2 heartbeats over the run, got %d", len(beats))
	}
	first, ok := beats[0].(map[string]any)
	if !ok || first["files"] == nil {
		t.Errorf("heartbeat details = %v", beats[0])
	}
}

func TestRunWithHeartbeatsPropagatesError(t *testing.T) {
	want := fmt.Errorf("boom")
	_, err := RunWithHeartbeats(context.Background(), time.Hour, "/nonexistent",
		nil,
		func(ctx context.Context) (RunResult, error) { return RunResult{}, want })
	if err != want {
		t.Errorf("err = %v, want %v", err, want)
	}
}

// --- static server: jail + serving ------------------------------------------

func deployFixture(t *testing.T) (*StaticServer, string) {
	t.Helper()
	ws, _ := newTestWorkspace(t)
	artDir, err := ws.Prepare("run-77")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewFakeRunner().Run(context.Background(), RunRequest{
		RunID: "run-77", ArtifactDir: artDir, Brief: "Кофейня «Пар»", SpecSummary: "s",
	}); err != nil {
		t.Fatal(err)
	}
	srv, err := EnsureStaticServer("127.0.0.1:0", ws.Root())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return srv, "http://" + srv.Addr()
}

func get(t *testing.T, rawurl string) (int, string) {
	t.Helper()
	resp, err := http.Get(rawurl)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return resp.StatusCode, string(body)
}

func TestStaticServerServesJailedArtifact(t *testing.T) {
	_, base := deployFixture(t)
	code, body := get(t, base+"/run-77/index.html")
	if code != 200 {
		t.Fatalf("GET index.html = %d", code)
	}
	if !strings.Contains(body, "Кофейня «Пар»") || strings.Contains(body, PlaceholderBrand) {
		t.Errorf("served html wrong: %q", body)
	}
	// empty rel -> index.html
	if code, _ := get(t, base+"/run-77/"); code != 200 {
		t.Errorf("GET /run-77/ = %d, want 200", code)
	}
	// css/js inside the jail
	if code, body := get(t, base+"/run-77/styles.css"); code != 200 || !strings.Contains(body, "body{margin:0}") {
		t.Errorf("GET styles.css = %d %q", code, body)
	}
	if code, _ := get(t, base+"/run-77/assets/app.js"); code != 200 {
		t.Errorf("GET nested assets/app.js = %d, want 200", code)
	}
	// Bare 200 on the direct index.html URL — no 301 to "./" allowed
	// (http.ServeFile's index-redirect would break naive QA curl checks).
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Get(base + "/run-77/index.html")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Errorf("direct GET index.html = %d, want bare 200 (no redirect)", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "text/html; charset=utf-8" {
		t.Errorf("content-type = %q", ct)
	}
}

func TestStaticServerJailRejectsEscapesAndUnknownRuns(t *testing.T) {
	_, base := deployFixture(t)
	cases := []string{
		"/run-77/../../../../../../windows/win.ini",
		"/run-77/%2e%2e/%2e%2e/%2e%2e/bootstrap.ini",
		"/run-77/..%2f..%2f..%2fetc/passwd",
		"/run-77/../../etc/passwd",
		"/other-run/index.html", // never prepared
		"/",                     // no run id
		"/run%2d77/../run-77/x",
	}
	for _, p := range cases {
		code, _ := get(t, base+p)
		if code == 200 {
			t.Errorf("GET %s = 200, jail leak", p)
		}
	}
}

func TestStaticServerMethodAndMissing(t *testing.T) {
	_, base := deployFixture(t)
	resp, err := http.Post(base+"/run-77/index.html", "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("POST = %d, want 405", resp.StatusCode)
	}
	if code, _ := get(t, base+"/run-77/missing.html"); code != 404 {
		t.Errorf("missing file = %d, want 404", code)
	}
}

func TestEnsureStaticServerSingleton(t *testing.T) {
	ws, _ := newTestWorkspace(t)
	// The worker always passes the same cfg.DeployStaticAddr — that exact
	// repeated-Deploy path must reuse one server instance.
	s1, err := EnsureStaticServer("127.0.0.1:0-test-key", ws.Root())
	if err == nil {
		s1.Shutdown(context.Background())
		t.Fatal("invalid addr must fail to listen")
	}
	s1, err = EnsureStaticServer("127.0.0.1:0", ws.Root())
	if err != nil {
		t.Fatal(err)
	}
	defer s1.Shutdown(context.Background())
	s2, err := EnsureStaticServer("127.0.0.1:0", ws.Root())
	if err != nil {
		t.Fatal(err)
	}
	if s2 != s1 {
		t.Error("same addr must return the singleton instance")
	}
	// After shutdown the key is released and a fresh server can start.
	if err := s1.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	s3, err := EnsureStaticServer("127.0.0.1:0", ws.Root())
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Shutdown(context.Background())
	if s3 == s1 {
		t.Error("stopped singleton must be replaced")
	}
}
