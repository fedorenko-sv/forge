package metrics

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/registry"
)

// ---- prometheus assertion helpers -------------------------------------------
// Collectors live on the default registry and tests share it, so all
// assertions are delta-based (before → action → after) or use stage names
// unique to each test.

func gather(t *testing.T, name string) []*dto.Metric {
	t.Helper()
	fams, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range fams {
		if f.GetName() == name {
			return f.GetMetric()
		}
	}
	return nil
}

func labelsOf(m *dto.Metric) map[string]string {
	out := map[string]string{}
	for _, lp := range m.GetLabel() {
		out[lp.GetName()] = lp.GetValue()
	}
	return out
}

func counterValue(set []*dto.Metric, labels map[string]string) float64 {
	for _, m := range set {
		if eqLabels(labelsOf(m), labels) {
			return m.GetCounter().GetValue()
		}
	}
	return 0
}

func counterDelta(t *testing.T, before []*dto.Metric, name string, labels map[string]string) float64 {
	t.Helper()
	return counterValue(gather(t, name), labels) - counterValue(before, labels)
}

func histogram(t *testing.T, name string, labels map[string]string) *dto.Histogram {
	t.Helper()
	for _, m := range gather(t, name) {
		if eqLabels(labelsOf(m), labels) {
			return m.GetHistogram()
		}
	}
	return nil
}

func summaryCount(t *testing.T, name string, labels map[string]string) uint64 {
	t.Helper()
	for _, m := range gather(t, name) {
		if eqLabels(labelsOf(m), labels) {
			return m.GetSummary().GetSampleCount()
		}
	}
	return 0
}

func eqLabels(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range b {
		if a[k] != v {
			return false
		}
	}
	return true
}

// spyRegistry records PutStageRun calls (registry.Mem has no getter and the
// frozen interface exposes none).
type spyRegistry struct {
	registry.Registry
	runs []domain.StageRun
}

func (s *spyRegistry) PutStageRun(ctx context.Context, r domain.StageRun) error {
	s.runs = append(s.runs, r)
	return s.Registry.PutStageRun(ctx, r)
}

// ---- test stages -------------------------------------------------------------

type scoreActivity struct{}

func (scoreActivity) MetricProbeScore(_ context.Context, _ domain.ScoreInput) (domain.ScoreResult, error) {
	return domain.ScoreResult{
		Score: 0.7, Rationale: "ok",
		Cost: domain.Cost{TokensIn: 300, TokensOut: 90, Rubles: 0.3, Estimated: true},
	}, nil
}

func (scoreActivity) MetricProbeScoreFail(_ context.Context, _ domain.ScoreInput) (domain.ScoreResult, error) {
	return domain.ScoreResult{}, temporal.NewNonRetryableApplicationError("boom", "Permanent", nil)
}

// ---- activity interceptor ------------------------------------------------------

func TestActivityInterceptor_RecordsMetricsAndRegistry(t *testing.T) {
	suite := &testsuite.WorkflowTestSuite{}
	env := suite.NewTestActivityEnvironment()
	spy := &spyRegistry{Registry: registry.NewMem()}
	ic := New(spy, nil)
	env.SetWorkerOptions(worker.Options{Interceptors: ic.WorkerInterceptors()})
	act := scoreActivity{}
	env.RegisterActivity(act.MetricProbeScore)

	beforeAtt := gather(t, StageAttempts)
	beforeTok := gather(t, StageTokens)
	if _, err := env.ExecuteActivity(act.MetricProbeScore, domain.ScoreInput{}); err != nil {
		t.Fatal(err)
	}

	if d := counterDelta(t, beforeAtt, StageAttempts, map[string]string{"stage": "MetricProbeScore"}); d != 1 {
		t.Errorf("attempt counter delta = %v, want 1", d)
	}
	h := histogram(t, StageDuration, map[string]string{"stage": "MetricProbeScore", "status": "succeeded"})
	if h == nil || h.GetSampleCount() != 1 {
		t.Fatalf("stage duration histogram missing: %+v", h)
	}
	// tokens come from the ScoreResult cost contract via the interceptor
	// (unique stage name → series exists only if the interceptor counted).
	if got := counterDelta(t, beforeTok, StageTokens, map[string]string{"stage": "MetricProbeScore", "direction": "in", "estimated": "true"}); got != 300 {
		t.Errorf("tokens_in counter = %v, want 300", got)
	}
	if got := counterDelta(t, beforeTok, StageTokens, map[string]string{"stage": "MetricProbeScore", "direction": "out", "estimated": "true"}); got != 90 {
		t.Errorf("tokens_out counter = %v, want 90", got)
	}

	// exact attempt row in the registry (fixes missing attempt info noted
	// in runStage; wall-clock timestamps per docs/PLAN.md risk note).
	if len(spy.runs) != 1 {
		t.Fatalf("registry stage rows = %d, want 1: %+v", len(spy.runs), spy.runs)
	}
	row := spy.runs[0]
	if row.Stage != "MetricProbeScore" || row.Attempt != 1 || row.Status != domain.StageSucceeded {
		t.Errorf("stage row = %+v", row)
	}
	if row.StartedAt.IsZero() || row.EndedAt.Before(row.StartedAt) {
		t.Errorf("wall-clock timestamps missing: %+v", row)
	}
}

func TestActivityInterceptor_Failure(t *testing.T) {
	suite := &testsuite.WorkflowTestSuite{}
	env := suite.NewTestActivityEnvironment()
	spy := &spyRegistry{Registry: registry.NewMem()}
	ic := New(spy, nil)
	env.SetWorkerOptions(worker.Options{Interceptors: ic.WorkerInterceptors()})
	act := scoreActivity{}
	env.RegisterActivity(act.MetricProbeScoreFail)

	if _, err := env.ExecuteActivity(act.MetricProbeScoreFail, domain.ScoreInput{}); err == nil {
		t.Fatal("expected activity error")
	}
	h := histogram(t, StageDuration, map[string]string{"stage": "MetricProbeScoreFail", "status": "failed"})
	if h == nil || h.GetSampleCount() != 1 {
		t.Fatalf("failed-status histogram missing: %+v", h)
	}
	if len(spy.runs) != 1 || spy.runs[0].Status != domain.StageFailed || spy.runs[0].Error == "" {
		t.Errorf("failed stage row wrong: %+v", spy.runs)
	}
}

// ---- workflow interceptor -------------------------------------------------------

func (scoreActivity) MetricProbeScoreW(_ context.Context, _ domain.ScoreInput) (domain.ScoreResult, error) {
	return domain.ScoreResult{Score: 0.5, Rationale: "w", Cost: domain.Cost{TokensIn: 10, TokensOut: 5}}, nil
}

func outcomeWorkflow(ctx workflow.Context, in domain.WorkflowInput) (domain.RunOutcome, error) {
	ao := workflow.ActivityOptions{StartToCloseTimeout: time.Minute}
	ctx = workflow.WithActivityOptions(ctx, ao)
	var score domain.ScoreResult
	if err := workflow.ExecuteActivity(ctx, "MetricProbeScoreW", domain.ScoreInput{Task: in.Task}).Get(ctx, &score); err != nil {
		return domain.RunOutcome{}, err
	}
	return domain.RunOutcome{
		RunID:  workflow.GetInfo(ctx).WorkflowExecution.ID,
		Status: domain.StatusDone,
		Cost:   domain.Cost{TokensIn: 300, TokensOut: 90, Rubles: 1.5},
	}, nil
}

func TestWorkflowInterceptor_RunsTotalAndCost(t *testing.T) {
	suite := &testsuite.WorkflowTestSuite{}
	env := suite.NewTestWorkflowEnvironment()
	ic := New(registry.NewMem(), nil)
	env.SetWorkerOptions(worker.Options{Interceptors: ic.WorkerInterceptors()})
	env.RegisterActivity(scoreActivity{}.MetricProbeScoreW)
	env.RegisterWorkflow(outcomeWorkflow)

	before := gather(t, RunTotal)
	env.ExecuteWorkflow(outcomeWorkflow, domain.WorkflowInput{Task: domain.Task{ID: "t1", Kind: "landing", Brief: "b"}})
	if !env.IsWorkflowCompleted() || env.GetWorkflowError() != nil {
		t.Fatalf("workflow did not complete: %v", env.GetWorkflowError())
	}
	// The test env replays: the dedupe map must keep the count at exactly 1.
	if d := counterDelta(t, before, RunTotal, map[string]string{"status": "done"}); d != 1 {
		t.Errorf("runs_total{done} delta = %v, want exactly 1 (replay dedupe)", d)
	}
	if n := summaryCount(t, RunCostRubles, map[string]string{"task_kind": "landing"}); n != 1 {
		t.Errorf("run cost summary samples = %d, want exactly 1 (replay dedupe)", n)
	}
}

// ---- unit helpers ---------------------------------------------------------------

func TestExtractCost(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want float64
		ok   bool
	}{
		{"score", domain.ScoreResult{Cost: domain.Cost{Rubles: 1}}, 1, true},
		{"qa", domain.QAReport{Verdict: domain.QAVerdict{Cost: domain.Cost{Rubles: 2}}}, 2, true},
		{"qa-ptr", &domain.QAReport{Verdict: domain.QAVerdict{Cost: domain.Cost{Rubles: 3}}}, 3, true},
		{"generic-json", map[string]any{"cost": domain.Cost{Rubles: 4}}, 4, true},
		{"none", "queue-id-7", 0, false},
	}
	for _, c := range cases {
		got, ok := extractCost(c.in)
		if ok != c.ok || (c.ok && got.Rubles != c.want) {
			t.Errorf("%s: extractCost = %+v,%v want rubles=%v,%v", c.name, got, ok, c.want, c.ok)
		}
	}
}

func TestTaskKind(t *testing.T) {
	in := domain.WorkflowInput{Task: domain.Task{Kind: "landing"}}
	if got := taskKind([]any{in}); got != "landing" {
		t.Errorf("taskKind = %q", got)
	}
	if got := taskKind([]any{}); got != "unknown" {
		t.Errorf("taskKind empty = %q", got)
	}
}
