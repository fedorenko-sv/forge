// WP-3 replay tests: ForgePipeline in the Temporal test environment with a
// hand-rolled orchestrator.Activities fake. Network-free and deterministic —
// this suite is the only real detector of workflow non-determinism
// (architecture-review R1), so it walks every branch of the fail routing:
// happy path, QA auto-regeneration, QA budget, approve/reject signals,
// reject limit and cost aggregation.
package orchestrator_test

import (
	"context"
	"math"
	"strings"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/testsuite"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
)

// ---- fake activities ---------------------------------------------------------

type fakeActivities struct {
	mu sync.Mutex

	scoreInputs    []domain.ScoreInput
	planInputs     []domain.PlanInput
	specInputs     []domain.SpecInput
	codegenInputs  []domain.CodegenInput
	deployInputs   []domain.DeployInput
	qaInputs       []domain.QAInput
	approvalInputs []domain.ApprovalRequest

	// qaReplies are consumed in order; the last entry repeats forever.
	qaReplies []domain.QAVerdict
}

// contract guard: the fake must track the frozen activity interface.
var _ orchestrator.Activities = (*fakeActivities)(nil)

// Canned per-stage costs, deliberately distinct so both RunOutcome.Cost
// aggregation and per-StageRun cost placement are falsifiable.
var (
	costScore   = domain.Cost{TokensIn: 300, TokensOut: 90, Rubles: 0.117}
	costPlan    = domain.Cost{TokensIn: 500, TokensOut: 220, Rubles: 0.216}
	costSpec    = domain.Cost{TokensIn: 600, TokensOut: 260, Rubles: 0.258}
	costCodegen = domain.Cost{TokensIn: 4000, TokensOut: 2000, Rubles: 10}
	costQA      = domain.Cost{TokensIn: 1500, TokensOut: 180, Rubles: 4.2, Estimated: true}
)

func qaPass() domain.QAVerdict {
	return domain.QAVerdict{Pass: true, Summary: "all mandatory criteria hold",
		Checks: []domain.QACheck{{CriterionID: "c1", Pass: true, Note: "hero, menu, contact rendered"}},
		Cost:   costQA}
}

func qaFail(note string) domain.QAVerdict {
	return domain.QAVerdict{Pass: false, Summary: "c2 broken",
		Checks: []domain.QACheck{
			{CriterionID: "c1", Pass: true, Note: "rendered"},
			{CriterionID: "c2", Pass: false, Note: note},
		},
		Cost: costQA}
}

func (a *fakeActivities) Score(_ context.Context, in domain.ScoreInput) (domain.ScoreResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.scoreInputs = append(a.scoreInputs, in)
	return domain.ScoreResult{Score: 0.8, Rationale: "fake triage", Cost: costScore}, nil
}

func (a *fakeActivities) Plan(_ context.Context, in domain.PlanInput) (domain.PlanResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.planInputs = append(a.planInputs, in)
	return domain.PlanResult{
		Stages: []domain.PlanStage{{Name: "hero", Goal: "hero block"}},
		Criteria: []domain.PlanCriterion{
			{ID: "c1", Text: "page renders hero, menu, contact", Mandatory: true},
			{ID: "c2", Text: "feedback form shows thank-you on submit", Mandatory: true},
		},
		Cost: costPlan,
	}, nil
}

func (a *fakeActivities) Spec(_ context.Context, in domain.SpecInput) (domain.SpecResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.specInputs = append(a.specInputs, in)
	res := domain.SpecResult{Summary: "fake spec", Sections: []domain.SpecSection{{Title: "Hero", Body: "…"}}, Cost: costSpec}
	if in.Feedback != "" {
		res.FeedbackApplied = "fake: feedback applied"
	}
	return res, nil
}

func (a *fakeActivities) Codegen(_ context.Context, in domain.CodegenInput) (domain.CodegenResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.codegenInputs = append(a.codegenInputs, in)
	return domain.CodegenResult{
		Artifact: domain.FileRef{RelPath: "artifact", Kind: "artifact-dir"},
		Entry:    domain.FileRef{RelPath: "artifact/index.html", Kind: "file"},
		Cost:     costCodegen,
	}, nil
}

func (a *fakeActivities) Deploy(_ context.Context, in domain.DeployInput) (domain.DeployResult, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.deployInputs = append(a.deployInputs, in)
	return domain.DeployResult{BaseURL: "http://127.0.0.1:8095/" + in.RunID + "/", RootDir: "ws/" + in.RunID}, nil
}

func (a *fakeActivities) BrowserQA(_ context.Context, in domain.QAInput) (domain.QAReport, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.qaInputs = append(a.qaInputs, in)
	v := qaPass()
	if n := len(a.qaReplies); n > 0 {
		v = a.qaReplies[0]
		if n > 1 {
			a.qaReplies = a.qaReplies[1:]
		}
	}
	return domain.QAReport{Verdict: v}, nil
}

func (a *fakeActivities) RequestApproval(_ context.Context, in domain.ApprovalRequest) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.approvalInputs = append(a.approvalInputs, in)
	return "apr-000001", nil
}

// ---- harness -----------------------------------------------------------------

func newEnv(t *testing.T, f *fakeActivities) *testsuite.TestWorkflowEnvironment {
	t.Helper()
	suite := &testsuite.WorkflowTestSuite{}
	s := suite.NewTestWorkflowEnvironment()
	s.RegisterWorkflow(orchestrator.ForgePipeline)
	s.RegisterActivity(f)
	return s
}

func baseInput() domain.WorkflowInput {
	return domain.WorkflowInput{Task: domain.Task{ID: "t1", Brief: "landing for cafe 'Par'", Kind: "landing"}}
}

func approveSignal(s *testsuite.TestWorkflowEnvironment, after time.Duration) {
	s.RegisterDelayedCallback(func() {
		s.SignalWorkflow(orchestrator.SignalApprovalDecided,
			domain.ApprovalDecision{Approved: true, DecidedBy: "test:approve"})
	}, after)
}

func rejectSignal(s *testsuite.TestWorkflowEnvironment, after time.Duration, feedback string) {
	s.RegisterDelayedCallback(func() {
		s.SignalWorkflow(orchestrator.SignalApprovalDecided,
			domain.ApprovalDecision{Approved: false, Feedback: feedback, DecidedBy: "test:reject"})
	}, after)
}

func runOK(t *testing.T, s *testsuite.TestWorkflowEnvironment, in domain.WorkflowInput) domain.RunOutcome {
	t.Helper()
	s.ExecuteWorkflow(orchestrator.ForgePipeline, in)
	if !s.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := s.GetWorkflowError(); err != nil {
		t.Fatalf("workflow error: %v", err)
	}
	var out domain.RunOutcome
	if err := s.GetWorkflowResult(&out); err != nil {
		t.Fatalf("decode outcome: %v", err)
	}
	return out
}

func stageCount(out domain.RunOutcome, stage string) int {
	n := 0
	for _, st := range out.Stages {
		if st.Stage == stage {
			n++
		}
	}
	return n
}

func stageRun(t *testing.T, out domain.RunOutcome, stage string, idx int) domain.StageRun {
	t.Helper()
	n := 0
	for _, st := range out.Stages {
		if st.Stage == stage {
			if n == idx {
				return st
			}
			n++
		}
	}
	t.Fatalf("no stage run #%d for %s in %+v", idx, stage, out.Stages)
	return domain.StageRun{}
}

func almostEq(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

// ---- tests -------------------------------------------------------------------

// Happy path: score→plan→spec→codegen→deploy→QA(pass)→approval signal → done,
// with the stage ledger recorded in canonical order and costs aggregated from
// every cost-bearing stage.
func TestHappyPathApproveDone(t *testing.T) {
	f := &fakeActivities{}
	s := newEnv(t, f)
	approveSignal(s, 0)
	out := runOK(t, s, baseInput())

	if out.Status != domain.StatusDone {
		t.Fatalf("status=%s want done", out.Status)
	}
	if out.Decision == nil || !out.Decision.Approved {
		t.Fatalf("decision not recorded as approved: %+v", out.Decision)
	}
	if out.BaseURL == "" {
		t.Error("BaseURL must come from Deploy")
	}
	if out.AutoRegens != 0 || out.RejectRounds != 0 {
		t.Errorf("clean round must show no loops: %+v", out)
	}
	wantOrder := domain.AllStages
	if len(out.Stages) != len(wantOrder) {
		t.Fatalf("stage ledger size=%d want %d (%+v)", len(out.Stages), len(wantOrder), out.Stages)
	}
	for i, name := range wantOrder {
		if out.Stages[i].Stage != name || out.Stages[i].Status != domain.StageSucceeded {
			t.Fatalf("stage ledger[%d]=%s/%s want %s/succeeded", i, out.Stages[i].Stage, out.Stages[i].Status, name)
		}
	}
	if len(f.specInputs) != 1 || f.specInputs[0].Feedback != "" {
		t.Errorf("spec must run once with empty feedback, got %+v", f.specInputs)
	}
	if len(f.approvalInputs) != 1 {
		t.Errorf("approval requested %d times, want 1", len(f.approvalInputs))
	}
}

func TestCostAggregationAcrossStages(t *testing.T) {
	f := &fakeActivities{}
	s := newEnv(t, f)
	approveSignal(s, 0)
	out := runOK(t, s, baseInput())

	wantIn := costScore.TokensIn + costPlan.TokensIn + costSpec.TokensIn + costCodegen.TokensIn + costQA.TokensIn
	wantOut := costScore.TokensOut + costPlan.TokensOut + costSpec.TokensOut + costCodegen.TokensOut + costQA.TokensOut
	wantRub := costScore.Rubles + costPlan.Rubles + costSpec.Rubles + costCodegen.Rubles + costQA.Rubles
	if out.Cost.TokensIn != wantIn || out.Cost.TokensOut != wantOut || !almostEq(out.Cost.Rubles, wantRub) {
		t.Fatalf("aggregate cost=%+v want {in:%d out:%d rubles:%v}", out.Cost, wantIn, wantOut, wantRub)
	}
	if !out.Cost.Estimated {
		t.Fatal("Estimated must be true: the QA cost is estimated (R7)")
	}
	// Per-stage cost placement (runStage records it on the StageRun).
	if got := stageRun(t, out, domain.StageScore, 0).Cost; got != costScore {
		t.Errorf("score stage cost=%+v want %+v", got, costScore)
	}
	if got := stageRun(t, out, domain.StageBrowserQA, 0).Cost; got != costQA {
		t.Errorf("qa stage cost=%+v want %+v", got, costQA)
	}
}

// Settled fail routing: a QA fail regenerates CODEGEN (with verdict feedback)
// and must NOT re-call Spec — one fixed cycle, spec re-entry is reject-only.
func TestQAFailRegeneratesCodegenWithoutSpecRecall(t *testing.T) {
	f := &fakeActivities{qaReplies: []domain.QAVerdict{qaFail("form does not submit"), qaPass()}}
	s := newEnv(t, f)
	approveSignal(s, 0)
	out := runOK(t, s, baseInput())

	if out.Status != domain.StatusDone {
		t.Fatalf("status=%s want done", out.Status)
	}
	if out.AutoRegens != 1 {
		t.Errorf("AutoRegens=%d want 1", out.AutoRegens)
	}
	if len(f.specInputs) != 1 {
		t.Fatalf("spec re-called on auto-regen: %d calls", len(f.specInputs))
	}
	if len(f.codegenInputs) != 2 || len(f.deployInputs) != 2 || len(f.qaInputs) != 2 {
		t.Fatalf("regen must re-run codegen/deploy/qa once: cg=%d dep=%d qa=%d",
			len(f.codegenInputs), len(f.deployInputs), len(f.qaInputs))
	}
	fb := f.codegenInputs[1].Feedback
	if !strings.Contains(fb, "QA failed") || !strings.Contains(fb, "c2") || !strings.Contains(fb, "form does not submit") {
		t.Errorf("regen codegen must carry the failing-check feedback, got %q", fb)
	}
	if len(out.SpecFeedbacks) != 0 {
		t.Errorf("auto-regen feedback must not pollute SpecFeedbacks: %+v", out.SpecFeedbacks)
	}
	if stageCount(out, domain.StageCodegen) != 2 {
		t.Errorf("stage ledger should hold 2 codegen records: %+v", out.Stages)
	}
	// Cost aggregates across the regen too.
	wantRub := costScore.Rubles + costPlan.Rubles + costSpec.Rubles + 2*costCodegen.Rubles + 2*costQA.Rubles
	if !almostEq(out.Cost.Rubles, wantRub) {
		t.Errorf("cost=%v want %v (regen doubles codegen+qa)", out.Cost.Rubles, wantRub)
	}
}

// QA budget: maxRegens=1 with a permanently failing judge → failed_qa,
// no approval request, no error (business outcome, not infra failure).
func TestQABudgetSpentFailsQA(t *testing.T) {
	f := &fakeActivities{qaReplies: []domain.QAVerdict{qaFail("still broken")}} // last reply repeats
	s := newEnv(t, f)
	in := baseInput()
	in.MaxAutoRegens = 1
	out := runOK(t, s, in)

	if out.Status != domain.StatusFailedQA {
		t.Fatalf("status=%s want failed_qa", out.Status)
	}
	if out.AutoRegens != 1 {
		t.Errorf("AutoRegens=%d want 1", out.AutoRegens)
	}
	if len(f.codegenInputs) != 2 || len(f.qaInputs) != 2 {
		t.Fatalf("expected 1 codegen + 1 regen then bail: cg=%d qa=%d", len(f.codegenInputs), len(f.qaInputs))
	}
	if len(f.specInputs) != 1 {
		t.Errorf("spec must not be re-called on QA failure: %d", len(f.specInputs))
	}
	if len(f.approvalInputs) != 0 {
		t.Errorf("failed QA must not reach approval: %+v", f.approvalInputs)
	}
	if out.Decision != nil {
		t.Errorf("no decision may be recorded: %+v", out.Decision)
	}
}

// Human reject with feedback re-enters the pipeline at Spec: the second Spec
// call must carry the non-empty feedback, and the ledger records the round.
func TestRejectRoundRecallsSpecWithFeedback(t *testing.T) {
	const fb = "make the hero darker and show opening hours"
	f := &fakeActivities{}
	s := newEnv(t, f)
	rejectSignal(s, 0, fb)
	approveSignal(s, time.Second)
	out := runOK(t, s, baseInput())

	if out.Status != domain.StatusDone {
		t.Fatalf("status=%s want done (round 2 approved)", out.Status)
	}
	if out.RejectRounds != 1 {
		t.Errorf("RejectRounds=%d want 1", out.RejectRounds)
	}
	if len(f.specInputs) != 2 {
		t.Fatalf("spec calls=%d want 2", len(f.specInputs))
	}
	if f.specInputs[0].Feedback != "" {
		t.Errorf("first spec round must have empty feedback: %q", f.specInputs[0].Feedback)
	}
	if f.specInputs[1].Feedback != fb {
		t.Errorf("second spec round feedback=%q want %q", f.specInputs[1].Feedback, fb)
	}
	if len(out.SpecFeedbacks) != 1 || out.SpecFeedbacks[0] != fb {
		t.Errorf("SpecFeedbacks=%v want [%q]", out.SpecFeedbacks, fb)
	}
	if out.Decision == nil || !out.Decision.Approved {
		t.Errorf("final decision must be the approval, got %+v", out.Decision)
	}
	if len(f.codegenInputs) != 2 || len(f.deployInputs) != 2 || len(f.qaInputs) != 2 || len(f.approvalInputs) != 2 {
		t.Errorf("reject round must replay spec→approval: cg=%d dep=%d qa=%d apr=%d",
			len(f.codegenInputs), len(f.deployInputs), len(f.qaInputs), len(f.approvalInputs))
	}
}

// Reject limit: MaxRejects=2 means rounds 1 and 2 re-run the chain and the
// third reject terminates as failed_reject_limit (result, not error).
func TestRejectLimitExhausted(t *testing.T) {
	f := &fakeActivities{}
	s := newEnv(t, f)
	rejectSignal(s, 0, "v1 not ok")
	rejectSignal(s, time.Second, "v2 not ok")
	rejectSignal(s, 2*time.Second, "v3 not ok")
	out := runOK(t, s, baseInput())

	if out.Status != domain.StatusFailedExhausted {
		t.Fatalf("status=%s want failed_reject_limit", out.Status)
	}
	if out.RejectRounds != orchestrator.DefaultMaxRejects+1 {
		t.Errorf("RejectRounds=%d want %d", out.RejectRounds, orchestrator.DefaultMaxRejects+1)
	}
	// one spec chain per round (2 repaired + the round that ended in bail),
	// score/plan run once per workflow, not per round.
	if len(f.specInputs) != 3 || len(f.approvalInputs) != 3 {
		t.Errorf("spec=%d approvals=%d want 3/3", len(f.specInputs), len(f.approvalInputs))
	}
	if len(f.scoreInputs) != 1 || len(f.planInputs) != 1 {
		t.Errorf("triage/plan must run once per workflow: score=%d plan=%d", len(f.scoreInputs), len(f.planInputs))
	}
	if out.Decision == nil || out.Decision.Approved {
		t.Errorf("terminal decision must be the last reject: %+v", out.Decision)
	}
	if len(out.SpecFeedbacks) != 2 {
		t.Errorf("SpecFeedbacks=%v want 2 entries (rounds 2 and 3 re-specified)", out.SpecFeedbacks)
	}
}

// Malformed input fails fast, before any activity runs.
func TestWorkflowInputValidation(t *testing.T) {
	f := &fakeActivities{}
	s := newEnv(t, f)
	s.ExecuteWorkflow(orchestrator.ForgePipeline, domain.WorkflowInput{Task: domain.Task{}})
	if !s.IsWorkflowCompleted() {
		t.Fatal("workflow did not complete")
	}
	if err := s.GetWorkflowError(); err == nil {
		t.Fatal("empty task must fail workflow input validation")
	}
	if len(f.scoreInputs) != 0 {
		t.Error("no activity may run for invalid input")
	}
}
