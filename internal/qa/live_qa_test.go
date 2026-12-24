//go:build qa_live

// WP-6 live integration check (one run, log in docs/wps/wp-6-notes.md):
// real MCPClient → mcpbrowser (:9101) → compose chromium, artifact served by
// the WP-5 static server after a fake-codegen deploy. Skips when mcpbrowser
// is not listening; requires the SAME WORKSPACE_ROOT on mcpbrowser and here.
//
//	go run ./cmd/mcpbrowser -http :9101         # env WORKSPACE_ROOT=<root>
//	WORKSPACE_ROOT=<root> go test -tags qa_live ./internal/qa -run Live -v
package qa

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/fedorenko-sv/forge/internal/browser"
	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/llm"
	"github.com/fedorenko-sv/forge/internal/sandbox"
)

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func TestLiveQaAgainstMCPBrowser(t *testing.T) {
	root, err := filepath.Abs(envOr("WORKSPACE_ROOT", "./workspace"))
	if err != nil {
		t.Fatal(err)
	}
	mcpURL := envOr("FORGE_MCP_URL", browser.DefaultMCPEndpoint)
	hostPort := strings.TrimPrefix(strings.TrimPrefix(mcpURL, "http://"), "https://")
	hostPort = strings.TrimSuffix(hostPort, "/")
	if i := strings.Index(hostPort, "/"); i >= 0 {
		hostPort = hostPort[:i]
	}
	conn, derr := net.DialTimeout("tcp", hostPort, 2*time.Second)
	if derr != nil {
		t.Skipf("mcpbrowser not listening at %s: %v", mcpURL, derr)
	}
	_ = conn.Close()

	const runID = "wp6-live-run"
	ws := sandbox.NewWorkspace(root, sandbox.DefaultScaffoldDir())
	if ws.ScaffoldDir() == "" {
		t.Skip("scaffold/landing not found (run from the repo or set FORGE_SCAFFOLD_DIR)")
	}
	artDir, err := ws.Prepare(runID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sandbox.NewFakeRunner().Run(context.Background(), sandbox.RunRequest{
		RunID: runID, RunDir: filepath.Join(root, runID), ArtifactDir: artDir,
		Brief: "live QA check", SpecSummary: "Forge WP-6 live integration",
	}); err != nil {
		t.Fatalf("fake codegen: %v", err)
	}
	staticAddr := envOr("FORGE_QA_LIVE_STATIC", ":8095")
	srv, err := sandbox.EnsureStaticServer(staticAddr, root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	// The QA browser lives in the compose container, so it must reach the
	// host server via host.docker.internal (integration flag for WP-8/9).
	baseURL := envOr("FORGE_QA_LIVE_BASE", "http://host.docker.internal"+staticAddr) + "/" + runID + "/"

	in := domain.QAInput{
		RunContext: domain.RunContext{RunID: runID, TaskID: "t-live"},
		BaseURL:    baseURL,
		Criteria: []domain.PlanCriterion{
			{ID: "c1", Text: "Page renders with hero, features and contact sections", Mandatory: true},
			{ID: "c2", Text: "Feedback form shows a thank-you state on submit", Mandatory: true},
		},
	}
	cl := browser.NewMCPClient(mcpURL)
	ctx := context.Background()
	if err := cl.Open(ctx, runID); err != nil {
		t.Fatalf("mcp open: %v", err)
	}
	defer func() {
		if err := cl.Close(ctx); err != nil {
			t.Errorf("close: %v", err)
		}
	}()

	ev, err := Walk(ctx, cl, in, func(s Step) { t.Logf("step %+v", s) })
	if err != nil {
		t.Fatalf("walk: %v", err)
	}
	for _, s := range ev.Screenshots {
		p := filepath.Join(root, filepath.FromSlash(s.RelPath))
		if info, serr := os.Stat(p); serr != nil || info.Size() == 0 {
			t.Errorf("screenshot not on disk: %s (%v)", p, serr)
		} else {
			t.Logf("screenshot ok: %s (%d bytes, sha %s…)", s.RelPath, info.Size(), s.SHA256[:8])
		}
	}

	chat := llm.Chat(llm.NewStageMock())
	if baseURL := os.Getenv("LLM_BASE_URL"); baseURL != "" {
		chat = &llm.OpenAIChat{BaseURL: baseURL, APIKey: os.Getenv("LLM_API_KEY")}
		t.Logf("judge via live mockllm %s", baseURL)
	}
	model, usage, err := Ask(ctx, JudgeDeps{Chat: chat, Model: "qa-live-judge", WorkspaceRoot: root}, in, ev)
	if err != nil {
		t.Fatalf("judge: %v", err)
	}
	v := Reconcile(in, ev, model)
	v.Cost = domain.Cost{TokensIn: int64(usage.PromptTokens), TokensOut: int64(usage.CompletionTokens), Estimated: usage.Estimated}
	rep := domain.QAReport{Verdict: v, Screenshots: ev.Screenshots, ConsoleErrors: ev.ConsoleErrors}
	if err := rep.Validate(); err != nil {
		t.Fatal(err)
	}
	t.Logf("verdict pass=%v checks=%d console=%d", v.Pass, len(v.Checks), len(ev.ConsoleErrors))
	for _, c := range v.Checks {
		t.Logf("  %s pass=%v note=%s", c.CriterionID, c.Pass, c.Note)
	}
	if !v.Pass {
		t.Fatalf("clean scaffold artifact must pass QA: %+v", v.Checks)
	}
	// Session gone after close is the WP-4 contract (idempotent close + gone).
	if err := cl.Close(ctx); err != nil {
		t.Errorf("second close must be idempotent: %v", err)
	}
	if _, err := cl.TextContent(ctx, "body"); !errors.Is(err, browser.ErrSessionGone) {
		t.Errorf("call after close: %v want ErrSessionGone", err)
	}
}
