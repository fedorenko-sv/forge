// WP-6 activity tests: BrowserQA wired with a scripted fake browser.Client
// and the stage-mock judge — no live MCP/Chromium/Temporal needed. The real
// integration path (mcpbrowser :9101 + compose chromium) is checked by
// cmd/forge-qa-live (docs/wps/wp-6-notes.md).
package activities

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/browser"
	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/llm"
)

// qaFake is the fake browser.Client for activity + guard tests: it plays the
// scaffold page (all id hooks readable, form submits cleanly) and records
// the session lifecycle so R3 (open → checks → close) is assertable.
type qaFake struct {
	texts  map[string]string
	closed int
	opened []string
	calls  []string
	// failForm makes the thank-you selector error out (QA-fail scenario).
	failForm bool
}

var _ browser.Client = (*qaFake)(nil)

func newQaFake() *qaFake {
	return &qaFake{texts: map[string]string{
		"#hero-title":   "Кофейня «Пар»",
		"#form-success": "Спасибо! Заявка принята.",
	}}
}

func (f *qaFake) Open(_ context.Context, runID string) error {
	f.opened = append(f.opened, runID)
	return nil
}
func (f *qaFake) Navigate(_ context.Context, url string) error {
	f.calls = append(f.calls, "navigate "+url)
	return nil
}
func (f *qaFake) Click(_ context.Context, sel string) error {
	f.calls = append(f.calls, "click "+sel)
	return nil
}
func (f *qaFake) Fill(_ context.Context, sel, _ string) error {
	f.calls = append(f.calls, "fill "+sel)
	return nil
}
func (f *qaFake) Screenshot(_ context.Context, name string, _ bool) (domain.FileRef, error) {
	return domain.FileRef{RelPath: "run-x/qa/" + name + ".png", Kind: "screenshot",
		SHA256: "deadbeef", Size: 512, MimeType: "image/png"}, nil
}
func (f *qaFake) TextContent(_ context.Context, sel string) (string, error) {
	if f.failForm && sel == "#form-success" {
		return "", fmt.Errorf("selector %s not found", sel)
	}
	return f.texts[sel], nil
}
func (f *qaFake) ConsoleErrors(context.Context) ([]string, error) { return nil, nil }
func (f *qaFake) Close(context.Context) error                     { f.closed++; return nil }

func qaInput() domain.QAInput {
	return domain.QAInput{
		RunContext: domain.RunContext{RunID: "run-x", TaskID: "t-x"},
		BaseURL:    "http://localhost:8095/run-x/",
		Criteria: []domain.PlanCriterion{
			{ID: "c1", Text: "Page renders with hero section", Mandatory: true},
			{ID: "c2", Text: "Feedback form shows a thank-you state on submit", Mandatory: true},
		},
	}
}

func qaForge(fake browser.Client, chat llm.Chat, ws string) *Forge {
	return New(Deps{
		Cfg:     &config.Config{WorkspaceRoot: ws, JudgeModel: "test-vision"},
		Chat:    chat,
		Browser: fake,
	}, quietLog())
}

// Happy path: open → walk (navigate/fill/click/shot) → judge fixture → code
// PASS → close. Offline judge = the frozen FORGE_STAGE:judge stage fixture.
func TestBrowserQAHappyPathVerdictAndLifecycle(t *testing.T) {
	fake := newQaFake()
	f := qaForge(fake, llm.NewStageMock(), t.TempDir())

	rep, err := f.BrowserQA(context.Background(), qaInput())
	if err != nil {
		t.Fatal(err)
	}
	if err := rep.Validate(); err != nil {
		t.Fatalf("report: %v", err)
	}
	if !rep.Verdict.Pass || len(rep.Verdict.Checks) != 2 {
		t.Fatalf("verdict: %+v", rep.Verdict)
	}
	for _, c := range rep.Verdict.Checks {
		if c.Evidence == nil {
			t.Errorf("check %s lost screenshot evidence", c.CriterionID)
		}
	}
	if len(rep.Screenshots) == 0 {
		t.Fatal("QAReport must carry screenshot FileRefs")
	}
	if rep.Verdict.Cost.TokensIn == 0 {
		t.Error("judge usage must be accounted into verdict cost")
	}
	// Session lifecycle (R3): exactly one Open keyed by run id, one Close even
	// on the success path (defer).
	if len(fake.opened) != 1 || fake.opened[0] != "run-x" {
		t.Errorf("opens=%v", fake.opened)
	}
	if fake.closed != 1 {
		t.Errorf("closes=%d want 1", fake.closed)
	}
	joined := strings.Join(fake.calls, "\n")
	for _, want := range []string{"navigate http://localhost:8095/run-x/",
		"fill #contact-name", "click #contact-submit"} {
		if !strings.Contains(joined, want) {
			t.Errorf("script missing %q:\n%s", want, joined)
		}
	}
}

// A broken form must produce a QA FAIL as a normal result (the workflow
// regenerates) — the judge fixture's optimistic PASS is overridden by the
// failed machine observation.
func TestBrowserQAFailIsResultNotError(t *testing.T) {
	fake := newQaFake()
	fake.failForm = true
	f := qaForge(fake, llm.NewStageMock(), t.TempDir())

	rep, err := f.BrowserQA(context.Background(), qaInput())
	if err != nil {
		t.Fatalf("QA fail must not error the activity: %v", err)
	}
	if rep.Verdict.Pass {
		t.Fatal("broken form must not pass")
	}
	feedback := rep.Verdict.FeedbackText()
	if !strings.Contains(feedback, "c2") {
		t.Errorf("feedback must name the failed criterion: %q", feedback)
	}
	if fake.closed != 1 { // close still happened on the fail path (defer)
		t.Errorf("session must be closed on fail path, closes=%d", fake.closed)
	}
}

// Input validation: no BaseURL / no criteria are wiring errors, not verdicts.
func TestBrowserQAInputValidation(t *testing.T) {
	f := qaForge(newQaFake(), llm.NewStageMock(), t.TempDir())
	if _, err := f.BrowserQA(context.Background(), domain.QAInput{RunContext: domain.RunContext{RunID: "r"}}); err == nil {
		t.Error("empty base_url must error")
	}
	if _, err := f.BrowserQA(context.Background(), domain.QAInput{
		RunContext: domain.RunContext{RunID: "r"}, BaseURL: "http://x/"}); err == nil {
		t.Error("empty criteria must error")
	}
}
