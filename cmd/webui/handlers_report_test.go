package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/report"
)

// ---- path jail -----------------------------------------------------------------

func TestResolveWorkspaceFile(t *testing.T) {
	root := filepath.Clean(string(filepath.Separator) + "base" + string(filepath.Separator) + "ws")
	join := func(parts ...string) string { return filepath.Join(append([]string{root}, parts...)...) }
	ok := []struct{ run, rel, want string }{
		{"r1", "qa/hero.png", join("r1", "qa", "hero.png")},
		{"r1", "qa/../qa/hero.png", join("r1", "qa", "hero.png")},
		{"r1", "artifact/index.html", join("r1", "artifact", "index.html")},
		{"r1", "/qa/hero.png", join("r1", "qa", "hero.png")},
	}
	for _, c := range ok {
		got, err := resolveWorkspaceFile(root, c.run, c.rel)
		if err != nil || got != c.want {
			t.Errorf("resolve(%q,%q) = %q,%v want %q", c.run, c.rel, got, err, c.want)
		}
	}
	bad := []struct{ run, rel string }{
		{"r1", "../../etc/passwd"},
		{"r1", "qa/../../../secret"},
		{"..", "x"},
		{"r1", ""},
		{"r1", "."},
	}
	for _, c := range bad {
		if got, err := resolveWorkspaceFile(root, c.run, c.rel); err == nil {
			t.Errorf("resolve(%q,%q) = %q; must be rejected", c.run, c.rel, got)
		}
	}
}

// ---- file handler end to end ------------------------------------------------------

func TestFileHandler_ServesAndJails(t *testing.T) {
	root := t.TempDir()
	run := "forge-run-t1"
	pngDir := filepath.Join(root, run, "qa")
	if err := os.MkdirAll(pngDir, 0o755); err != nil {
		t.Fatal(err)
	}
	png := []byte{0x89, 'P', 'N', 'G', 1, 2, 3, 4}
	if err := os.WriteFile(filepath.Join(pngDir, "hero.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(root, "other-run")
	if err := os.MkdirAll(other, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "s.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}

	a := &app{cfg: &config.Config{WorkspaceRoot: root}, log: slog.New(slog.DiscardHandler)}
	mux := http.NewServeMux()
	mux.Handle("GET /files/{run_id}/", http.StripPrefix("/files/", a.fileHandler()))

	// happy path
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/files/forge-run-t1/qa/hero.png", nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), png) {
		t.Fatalf("hero.png: code=%d body=%v", rec.Code, rec.Body.Bytes())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("content-type = %q, want image/png", ct)
	}

	// traversal attempts must never serve the foreign run's file
	for _, bad := range []string{
		"/files/forge-run-t1/../other-run/s.txt",
		"/files/forge-run-t1/qa/../../other-run/s.txt",
		"/files/forge-run-t1/%2e%2e/other-run/s.txt",
		"/files/bad..run/x",
	} {
		req := httptest.NewRequest(http.MethodGet, bad, nil)
		req.URL.Opaque = bad // keep the raw (uncleaned) target like a hostile client
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "secret") {
			t.Errorf("%s leaked secret: %s", bad, rec.Body.String())
		}
	}
}

// ---- report page ------------------------------------------------------------------

type stubReportBuilder struct {
	rep *report.Report
	err error
}

func (s *stubReportBuilder) Build(_ context.Context, _ string) (*report.Report, error) {
	return s.rep, s.err
}

func TestRunsPage_RendersSevenStages(t *testing.T) {
	start := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	rep := &report.Report{
		RunID: "forge-run-t1", Status: "done", Brief: "cafe Par", Kind: "landing",
		BaseURL: "http://localhost:8095/forge-run-t1/", CostRubles: 4.2,
		GeneratedAt: start,
		Media:       map[string]string{"qa/hero.png": "/files/forge-run-t1/qa/hero.png"},
	}
	for _, s := range []string{"Score", "Plan", "Spec", "Codegen", "Deploy", "BrowserQA", "RequestApproval"} {
		st := start
		sec := report.StageSection{Stage: s, Status: "succeeded", Attempts: 1, Summary: "ok " + s,
			ScheduledAt: &st, StartedAt: &st, CompletedAt: &st, DurationSeconds: 2.5,
			Input: map[string]any{"run_id": "forge-run-t1"}, Output: map[string]any{"x": 1}}
		if s == "BrowserQA" {
			sec.Media = []string{"qa/hero.png"}
		}
		rep.History = append(rep.History, sec)
	}
	a := &app{cfg: &config.Config{WorkspaceRoot: t.TempDir()}, log: slog.New(slog.DiscardHandler), report: &stubReportBuilder{rep: rep}}
	mux := http.NewServeMux()
	registerReportRoutes(mux, a) // a.temporal nil → stub builder kept

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/runs/forge-run-t1", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	for _, want := range []string{"forge-run-t1", "Score", "RequestApproval", "/files/forge-run-t1/qa/hero.png", "cafe Par", "4.20"} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}

	// bad run ids rejected
	for _, bad := range []string{"/runs/bad..id", "/runs/../etc"} {
		req := httptest.NewRequest(http.MethodGet, bad, nil)
		req.URL.Opaque = bad
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			t.Errorf("%s accepted", bad)
		}
	}
}
