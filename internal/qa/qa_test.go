// WP-6 unit tests (network-free): scripted walk on a fake browser.Client,
// code-verified reconciliation, judge fixtures incl. repair loop, budget.
package qa

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/browser"
	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/llm"
)

// ---- fake browser.Client ----------------------------------------------------

// fakeBrowser records the driven script; per-selector texts and tool errors
// are pre-programmed, mimicking the scaffold page.
type fakeBrowser struct {
	texts     map[string]string
	failOn    map[string]error // tool name or selector → error
	calls     []string
	closed    int
	openedRun string
}

func (b *fakeBrowser) rec(s string) { b.calls = append(b.calls, s) }

func (b *fakeBrowser) errFor(tool, sel string) error {
	if e, ok := b.failOn[tool]; ok {
		return e
	}
	if sel != "" {
		if e, ok := b.failOn[sel]; ok {
			return e
		}
	}
	return nil
}

func (b *fakeBrowser) Open(_ context.Context, runID string) error {
	b.rec("open")
	b.openedRun = runID
	return b.errFor("open", "")
}
func (b *fakeBrowser) Navigate(_ context.Context, url string) error {
	b.rec("navigate " + url)
	return b.errFor("navigate", "")
}
func (b *fakeBrowser) Click(_ context.Context, sel string) error {
	b.rec("click " + sel)
	return b.errFor("click", sel)
}
func (b *fakeBrowser) Fill(_ context.Context, sel, text string) error {
	b.rec(fmt.Sprintf("fill %s %q", sel, text))
	return b.errFor("fill", sel)
}
func (b *fakeBrowser) Screenshot(_ context.Context, name string, full bool) (domain.FileRef, error) {
	b.rec(fmt.Sprintf("shot %s full=%v", name, full))
	if e := b.errFor("screenshot", ""); e != nil {
		return domain.FileRef{}, e
	}
	return domain.FileRef{RelPath: "run-1/qa/" + name + ".png", Kind: "screenshot",
		SHA256: strings.Repeat("a", 8), Size: 1024, MimeType: "image/png"}, nil
}
func (b *fakeBrowser) TextContent(_ context.Context, sel string) (string, error) {
	b.rec("text " + sel)
	if e := b.errFor("text", sel); e != nil {
		return "", e
	}
	return b.texts[sel], nil
}
func (b *fakeBrowser) ConsoleErrors(context.Context) ([]string, error) {
	b.rec("console")
	return nil, b.errFor("console", "")
}
func (b *fakeBrowser) Close(context.Context) error {
	b.rec("close")
	b.closed++
	return nil
}

func scaffoldBrowser() *fakeBrowser {
	return &fakeBrowser{texts: map[string]string{
		"#hero-title":     "Кофейня «Пар»",
		"#features-title": "Преимущества",
		"#form-success":   "Спасибо! Заявка принята.",
	}}
}

func qaInput(criteria ...domain.PlanCriterion) domain.QAInput {
	return domain.QAInput{
		RunContext: domain.RunContext{RunID: "run-1", TaskID: "t1"},
		BaseURL:    "http://localhost:8095/run-1/",
		Criteria:   criteria,
	}
}

// ---- walk --------------------------------------------------------------------

func TestWalkFormCriterionRunsSubmitFlowAndCapturesEvidence(t *testing.T) {
	fb := scaffoldBrowser()
	in := qaInput(
		domain.PlanCriterion{ID: "c1", Text: "Page renders with hero section", Mandatory: true},
		domain.PlanCriterion{ID: "c2", Text: "Feedback form shows a thank-you state on submit", Mandatory: true},
	)
	ev, err := Walk(context.Background(), fb, in, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ev.Observations) != 2 {
		t.Fatalf("observations=%d", len(ev.Observations))
	}
	for _, o := range ev.Observations {
		if !o.Pass {
			t.Errorf("criterion %s failed: %s", o.CriterionID, o.Note)
		}
		if o.Shot == nil {
			t.Errorf("criterion %s has no screenshot evidence", o.CriterionID)
		}
	}
	// The form criterion must have driven fill → click submit → thank-you.
	want := []string{"fill #contact-name", "fill #contact-phone", "fill #contact-message",
		"click #contact-submit", "text #form-success"}
	joined := strings.Join(fb.calls, "\n")
	for _, w := range want {
		if !strings.Contains(joined, w) {
			t.Errorf("script missing %q; calls:\n%s", w, joined)
		}
	}
	// Landing full-page + render shot + filled/submitted form shots.
	if len(ev.Screenshots) < 4 {
		t.Fatalf("screenshots=%d want>=4", len(ev.Screenshots))
	}
}

func TestWalkRenderProbeFailsOnMissingSection(t *testing.T) {
	fb := scaffoldBrowser()
	delete(fb.texts, "#hero-title")
	fb.failOn = map[string]error{"#hero-title": fmt.Errorf("selector not found")}
	in := qaInput(domain.PlanCriterion{ID: "c1", Text: "hero title renders", Mandatory: true})
	ev, err := Walk(context.Background(), fb, in, nil)
	if err != nil {
		t.Fatal(err) // a failed probe is evidence, not an activity error
	}
	if ev.Observations[0].Pass {
		t.Fatal("missing section must fail the probe")
	}
}

func TestWalkPropagatesSessionGone(t *testing.T) {
	fb := scaffoldBrowser()
	fb.failOn = map[string]error{"navigate": fmt.Errorf("navigate: %w: closed explicitly", browser.ErrSessionGone)}
	if _, err := Walk(context.Background(), fb, qaInput(
		domain.PlanCriterion{ID: "c1", Text: "hero"}), nil); !errors.Is(err, browser.ErrSessionGone) {
		t.Fatalf("session-gone must propagate: %v", err)
	}
}

// ---- plan heuristics -----------------------------------------------------------

func TestPlanCriteriaRoutesFormVsSections(t *testing.T) {
	plans := PlanCriteria([]domain.PlanCriterion{
		{ID: "a", Text: "Форма обратной связи отправляется и показывает спасибо"},
		{ID: "b", Text: "Submit button shows success on the feedback form"},
		{ID: "c", Text: "Блок Преимущества содержит три пункта"},
		{ID: "d", Text: "Заголовок главной страницы виден"},
		{ID: "e", Text: "Что-то совсем общее"},
	})
	if !plans[0].FormFlow || !plans[1].FormFlow {
		t.Errorf("form criteria not routed to the form flow: %+v", plans[:2])
	}
	if plans[2].SectionSelector != "#features-title" {
		t.Errorf("features criterion → %q", plans[2].SectionSelector)
	}
	if plans[3].SectionSelector != "#hero-title" {
		t.Errorf("hero criterion → %q", plans[3].SectionSelector)
	}
	if plans[4].FormFlow || plans[4].SectionSelector != "" {
		t.Errorf("generic criterion should get the bare render probe: %+v", plans[4])
	}
}

// ---- reconcile: code is the authority ------------------------------------------

func judgeVerdict(pass bool, checks ...domain.QACheck) domain.QAVerdict {
	return domain.QAVerdict{Pass: pass, Summary: "judge says ok", Checks: checks}
}

func TestReconcileOverridesModelPassWhenMandatoryFails(t *testing.T) {
	in := qaInput(
		domain.PlanCriterion{ID: "c1", Text: "hero", Mandatory: true},
		domain.PlanCriterion{ID: "c2", Text: "form", Mandatory: true},
	)
	ev := &Evidence{Observations: []Observation{
		{CriterionID: "c1", Pass: true, Note: "hero ok"},
		{CriterionID: "c2", Pass: false, Note: "thank-you state missing"},
	}}
	// Model claims everything passes — the machine observation vetoes it.
	v := Reconcile(in, ev, judgeVerdict(true,
		domain.QACheck{CriterionID: "c1", Pass: true, Note: "ok"},
		domain.QACheck{CriterionID: "c2", Pass: true, Note: "looks fine"},
	))
	if v.Pass {
		t.Fatal("mandatory machine failure must override the model PASS")
	}
	if !strings.Contains(v.Summary, "code override") {
		t.Errorf("override must be visible in the summary: %q", v.Summary)
	}
	for _, c := range v.Checks {
		if c.CriterionID == "c2" && c.Pass {
			t.Error("c2 check must be failed")
		}
	}
}

func TestReconcileModelFailDowngradesEvenGreenProbe(t *testing.T) {
	in := qaInput(domain.PlanCriterion{ID: "c1", Text: "hero renders RU copy", Mandatory: true})
	ev := &Evidence{Observations: []Observation{{CriterionID: "c1", Pass: true, Note: "text present"}}}
	v := Reconcile(in, ev, judgeVerdict(false,
		domain.QACheck{CriterionID: "c1", Pass: false, Note: "copy is EN, brief asked RU"}))
	if v.Pass {
		t.Fatal("judge semantic fail must hold even when the probe was green")
	}
	if !strings.Contains(v.Checks[0].Note, "RU") {
		t.Errorf("judge note lost: %q", v.Checks[0].Note)
	}
}

func TestReconcileMissingJudgeCheckCountsAsFail(t *testing.T) {
	in := qaInput(domain.PlanCriterion{ID: "c9", Text: "hero", Mandatory: true})
	ev := &Evidence{Observations: []Observation{{CriterionID: "c9", Pass: true}}}
	v := Reconcile(in, ev, judgeVerdict(true)) // no checks at all
	if v.Pass || len(v.Checks) != 1 || v.Checks[0].Pass {
		t.Fatalf("skipped criterion must fail: %+v", v.Checks)
	}
}

func TestReconcileNonMandatoryFailureDoesNotBlockPass(t *testing.T) {
	in := qaInput(
		domain.PlanCriterion{ID: "c1", Text: "hero", Mandatory: true},
		domain.PlanCriterion{ID: "c2", Text: "nice-to-have animation", Mandatory: false},
	)
	ev := &Evidence{Observations: []Observation{
		{CriterionID: "c1", Pass: true}, {CriterionID: "c2", Pass: false, Note: "no animation"},
	}}
	v := Reconcile(in, ev, judgeVerdict(false,
		domain.QACheck{CriterionID: "c1", Pass: true, Note: "ok"},
		domain.QACheck{CriterionID: "c2", Pass: false, Note: "absent"},
	))
	if !v.Pass {
		t.Fatalf("only mandatory criteria gate the verdict: %+v", v.Checks)
	}
}

func TestReconcileQuotesConsoleErrorOnFailure(t *testing.T) {
	in := qaInput(domain.PlanCriterion{ID: "c1", Text: "form", Mandatory: true})
	ev := &Evidence{
		Observations:  []Observation{{CriterionID: "c1", Pass: false, Note: "submit error"}},
		ConsoleErrors: []string{"console.error: boom"},
	}
	v := Reconcile(in, ev, judgeVerdict(false, domain.QACheck{CriterionID: "c1", Pass: false, Note: "broken"}))
	if !strings.Contains(v.Checks[0].Note, "console.error: boom") {
		t.Errorf("console evidence not quoted: %q", v.Checks[0].Note)
	}
}

func TestReconcileDeterministicOrderAndFeedback(t *testing.T) {
	in := qaInput(
		domain.PlanCriterion{ID: "z1", Text: "a", Mandatory: true},
		domain.PlanCriterion{ID: "a2", Text: "b", Mandatory: true},
	)
	ev := &Evidence{Observations: []Observation{
		{CriterionID: "z1", Pass: false, Note: "z failed"},
		{CriterionID: "a2", Pass: true},
	}}
	v := Reconcile(in, ev, judgeVerdict(true,
		domain.QACheck{CriterionID: "z1", Pass: true},
		domain.QACheck{CriterionID: "a2", Pass: true}))
	if v.Checks[0].CriterionID != "a2" || v.Checks[1].CriterionID != "z1" {
		t.Fatalf("checks must follow sorted criterion ids: %+v", v.Checks)
	}
	fb := v.FeedbackText()
	if !strings.Contains(fb, "z1: z failed") {
		t.Fatalf("feedback must carry the failing note for codegen: %q", fb)
	}
}

// ---- judge ---------------------------------------------------------------------

func TestJudgePromptCarriesMockllmMarker(t *testing.T) {
	if !strings.HasPrefix(SystemPrompt(), "FORGE_STAGE:judge") {
		t.Fatalf("judge prompt must start with the fixture marker, got %q", SystemPrompt()[:40])
	}
}

// The stage mock's canned FORGE_STAGE:judge fixture must drive the judge
// end-to-end — this is the offline demo contract (cmd/mockllm fixtures).
func TestJudgeAgainstStageMockFixture(t *testing.T) {
	mock := llm.NewStageMock()
	in := qaInput(
		domain.PlanCriterion{ID: "c1", Text: "renders", Mandatory: true},
		domain.PlanCriterion{ID: "c2", Text: "form submits", Mandatory: true},
	)
	ev := &Evidence{
		Screenshots: []domain.FileRef{{RelPath: "run-1/qa/00_landing_full.png", Kind: "screenshot"}},
		Observations: []Observation{
			{CriterionID: "c1", Pass: true}, {CriterionID: "c2", Pass: true},
		},
	}
	v, usage, err := Ask(context.Background(), JudgeDeps{Chat: mock, WorkspaceRoot: t.TempDir()}, in, ev)
	if err != nil {
		t.Fatal(err)
	}
	if !v.Pass || len(v.Checks) != 2 || v.Summary == "" {
		t.Fatalf("fixture verdict broken: %+v", v)
	}
	if usage.PromptTokens == 0 {
		t.Fatal("usage must flow out of the judge turn")
	}
	// Vision contract: screenshots are attached as ImageRef parts resolved
	// under the workspace root (B1 — paths, never inline bytes).
	calls := mock.Calls
	last := calls[len(calls)-1]
	imgMsg := last.Messages[len(last.Messages)-1]
	if len(imgMsg.Images) != 1 ||
		!strings.Contains(filepath.ToSlash(imgMsg.Images[0].Path), "run-1/qa/00_landing_full.png") {
		t.Fatalf("image parts missing/broken: %+v", imgMsg.Images)
	}
	if !strings.Contains(imgMsg.Content, `"criterion_id": "c1"`) {
		t.Errorf("evidence packet must quote criterion ids:\n%s", imgMsg.Content)
	}
}

type scriptedChat struct {
	replies []string
	usage   llm.Usage
}

func (s *scriptedChat) Chat(_ context.Context, req llm.Request) (llm.Response, error) {
	if len(s.replies) == 0 {
		panic("scriptedChat: out of replies")
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	return llm.Response{Content: r, Usage: s.usage}, nil
}

func TestJudgeBrokenJSONGoesThroughRepairLoop(t *testing.T) {
	good := `{"pass":false,"summary":"form broken","checks":[{"criterion_id":"c1","pass":false,"note":"no thank-you"}]}`
	chat := &scriptedChat{replies: []string{
		"Sorry, I cannot format this as JSON.",
		"```json\n" + good + "\n```",
	}, usage: llm.Usage{PromptTokens: 100, CompletionTokens: 20}}
	in := qaInput(domain.PlanCriterion{ID: "c1", Text: "form", Mandatory: true})
	v, _, err := Ask(context.Background(),
		JudgeDeps{Chat: chat, WorkspaceRoot: t.TempDir()}, in, &Evidence{})
	if err != nil {
		t.Fatal(err)
	}
	if v.Pass || len(chat.replies) != 0 {
		t.Fatalf("repair loop did not consume both replies: %+v", v)
	}
}

// ---- payload budget (B1) ---------------------------------------------------------

func TestFitBudgetTrimsToSoftBudget(t *testing.T) {
	rep := domain.QAReport{Verdict: domain.QAVerdict{Pass: false, Summary: strings.Repeat("д", 2000)}}
	for i := 0; i < 40; i++ {
		rep.Verdict.Checks = append(rep.Verdict.Checks, domain.QACheck{
			CriterionID: fmt.Sprintf("c%02d", i), Pass: false, Note: strings.Repeat("z", 1500)})
	}
	for i := 0; i < 300; i++ {
		rep.ConsoleErrors = append(rep.ConsoleErrors, strings.Repeat("e", 300))
		rep.Screenshots = append(rep.Screenshots, domain.FileRef{
			RelPath: fmt.Sprintf("run-1/qa/shot_%03d.png", i), Kind: "screenshot", SHA256: strings.Repeat("f", 64)})
	}
	before, _ := json.Marshal(rep)
	saved, err := FitBudget(&rep, domain.PayloadBudgetSoft)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(rep)
	if len(after) > domain.PayloadBudgetSoft {
		t.Fatalf("still %d bytes after trim", len(after))
	}
	if saved != len(before)-len(after) || saved <= 0 {
		t.Fatalf("saved=%d before=%d after=%d", saved, len(before), len(after))
	}
	// Evidence index survives the trim: every FileRef is intact.
	if len(rep.Screenshots) != 300 {
		t.Fatalf("screenshots dropped: %d", len(rep.Screenshots))
	}
}

func TestFitBudgetNoOpForSmallReport(t *testing.T) {
	rep := domain.QAReport{Verdict: domain.QAVerdict{Pass: true, Summary: "ok",
		Checks: []domain.QACheck{{CriterionID: "c1", Pass: true}}}}
	saved, err := FitBudget(&rep, domain.PayloadBudgetSoft)
	if err != nil || saved != 0 {
		t.Fatalf("saved=%d err=%v", saved, err)
	}
}
