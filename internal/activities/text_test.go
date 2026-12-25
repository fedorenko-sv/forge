// WP-3 unit tests: Score/Plan/Spec against mocked Deps.Chat (network-free).
package activities

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/llm"
)

func quietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func testForge(chat llm.Chat) (*Forge, *llm.MockChat) {
	mock, _ := chat.(*llm.MockChat)
	if chat == nil {
		mock = llm.NewStageMock()
		chat = mock
	}
	f := New(Deps{
		Cfg:  &config.Config{LLMModel: "test-model", WorkspaceRoot: "ws"},
		Chat: chat,
	}, quietLog())
	return f, mock
}

func testTask() domain.Task {
	return domain.Task{ID: "t1", Brief: "landing for cafe 'Par'", Kind: "landing",
		Labels: map[string]string{"city": "lipetsk"}}
}

func llmCalls(mock *llm.MockChat) []llm.Request {
	// Tests are strictly sequential; MockChat's mutex is private and held
	// only during Chat, which has already returned here.
	return append([]llm.Request(nil), mock.Calls...)
}

// Each prompt must open with the FORGE_STAGE marker: llm.NewStageMock and
// cmd/mockllm key their canned fixtures off it — the offline demo path dies
// silently when the marker moves.
func TestStagePromptsCarryMockllmMarkers(t *testing.T) {
	for _, tc := range []struct{ name, prompt, marker string }{
		{"score", scoreSystemPrompt, "FORGE_STAGE:score"},
		{"plan", planSystemPrompt, "FORGE_STAGE:plan"},
		{"spec", specSystemPrompt, "FORGE_STAGE:spec"},
	} {
		if !strings.HasPrefix(tc.prompt, tc.marker) {
			t.Errorf("%s prompt must start with %q, got %q", tc.name, tc.marker, tc.prompt[:min(len(tc.prompt), 40)])
		}
	}
}

// The activity must drive the same fixtures the mockllm HTTP server serves,
// so the demo path (mockllm) and this test exercise one and the same contract.
func TestScoreAgainstStageMockFixtures(t *testing.T) {
	f, mock := testForge(nil)
	res, err := f.Score(context.Background(), domain.ScoreInput{Task: testTask()})
	if err != nil {
		t.Fatal(err)
	}
	if res.Score != 0.82 || res.Rationale == "" {
		t.Fatalf("fixture value not applied: %+v", res)
	}
	if res.Cost.TokensIn != 300 || res.Cost.TokensOut != 90 {
		t.Fatalf("cost not mapped from usage: %+v", res.Cost)
	}
	if res.Cost.Estimated {
		t.Fatal("usage came from the provider, Estimated must be false")
	}
	calls := llmCalls(mock)
	if len(calls) != 1 {
		t.Fatalf("want 1 chat call, got %d", len(calls))
	}
	c := calls[0]
	if c.StageHint != domain.StageScore || c.Model != "test-model" || !c.JSONMode {
		t.Fatalf("bad request shape: stage=%q model=%q json=%v", c.StageHint, c.Model, c.JSONMode)
	}
	if !strings.HasPrefix(c.Messages[0].Content, "FORGE_STAGE:score") {
		t.Errorf("system message must lead with the marker: %q", c.Messages[0].Content)
	}
	if !strings.Contains(c.Messages[1].Content, "landing for cafe") || !strings.Contains(c.Messages[1].Content, "city: lipetsk") {
		t.Errorf("user prompt lost the brief/labels: %q", c.Messages[1].Content)
	}
}

func TestPlanAgainstStageMockFixtures(t *testing.T) {
	f, _ := testForge(nil)
	score := domain.ScoreResult{Score: 0.82, Rationale: "clear scope", RedFlags: []string{"no brand book"}}
	res, err := f.Plan(context.Background(), domain.PlanInput{
		RunContext: domain.RunContext{RunID: "run-1", TaskID: "t1"},
		Task:       testTask(),
		Score:      score,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Stages) != 3 || len(res.Criteria) != 2 {
		t.Fatalf("fixture plan not applied: %+v", res)
	}
	if res.Criteria[0].ID != "c1" || !res.Criteria[0].Mandatory {
		t.Fatalf("bad criteria: %+v", res.Criteria)
	}
	if err := res.Validate(); err != nil {
		t.Fatalf("fixture plan must satisfy the domain validator: %v", err)
	}
	if res.Cost.TokensIn != 500 || res.Cost.TokensOut != 220 {
		t.Fatalf("cost not mapped from usage: %+v", res.Cost)
	}
}

func TestSpecAgainstStageMockFixtures(t *testing.T) {
	f, mock := testForge(nil)
	res, err := f.Spec(context.Background(), specInputWithFeedback(""))
	if err != nil {
		t.Fatal(err)
	}
	if res.Summary == "" || len(res.Sections) != 3 {
		t.Fatalf("fixture spec not applied: %+v", res)
	}
	if err := res.Validate(); err != nil {
		t.Fatalf("fixture spec must satisfy the domain validator: %v", err)
	}
	if res.FeedbackApplied != "" {
		t.Errorf("first round must not claim feedback was applied: %q", res.FeedbackApplied)
	}
	if res.Cost.TokensIn != 600 || res.Cost.TokensOut != 260 {
		t.Fatalf("cost not mapped from usage: %+v", res.Cost)
	}
	c := llmCalls(mock)[0]
	if !strings.Contains(c.Messages[1].Content, "criteria") {
		t.Error("spec prompt must carry the plan (criteria visible to the model)")
	}
}

func specInputWithFeedback(fb string) domain.SpecInput {
	return domain.SpecInput{
		RunContext: domain.RunContext{RunID: "run-1", TaskID: "t1"},
		Task:       testTask(),
		Plan: domain.PlanResult{
			Stages:   []domain.PlanStage{{Name: "hero", Goal: "hero block"}},
			Criteria: []domain.PlanCriterion{{ID: "c1", Text: "hero renders", Mandatory: true}},
		},
		Feedback: fb,
	}
}

// Reject-round contract: the feedback text must reach the model AND the
// result must carry a non-empty FeedbackApplied even when the canned model
// reply ignores the field (fixture does exactly that).
func TestSpecRejectRoundGuaranteesFeedbackApplied(t *testing.T) {
	const fb = "сделай форму обратной связи видимой без прокрутки"
	f, mock := testForge(nil)
	res, err := f.Spec(context.Background(), specInputWithFeedback(fb))
	if err != nil {
		t.Fatal(err)
	}
	if res.FeedbackApplied == "" {
		t.Fatal("FeedbackApplied must be filled on a reject round")
	}
	if !strings.Contains(res.FeedbackApplied, fb) {
		t.Errorf("fallback must restate the feedback, got %q", res.FeedbackApplied)
	}
	c := llmCalls(mock)[0]
	if !strings.Contains(c.Messages[1].Content, fb) || !strings.Contains(c.Messages[1].Content, "HUMAN REVIEW FEEDBACK") {
		t.Errorf("feedback was not injected into the prompt: %q", c.Messages[1].Content)
	}
}

// A model that always answers out-of-schema must escalate as an error after
// the bounded repair loop — the workflow's retry policy owns the next chance.
type badSchemaChat struct{ calls int }

func (b *badSchemaChat) Chat(_ context.Context, _ llm.Request) (llm.Response, error) {
	b.calls++
	return llm.Response{Content: `{"score":42,"rationale":"out of range"}`}, nil
}

func TestScoreInvalidSchemaEscalates(t *testing.T) {
	chat := &badSchemaChat{}
	f, _ := testForge(chat)
	if _, err := f.Score(context.Background(), domain.ScoreInput{Task: testTask()}); err == nil {
		t.Fatal("expected escalation error after the repair loop")
	}
	if want := llm.DefaultMaxRepairs + 1; chat.calls != want {
		t.Fatalf("expected %d chat calls (initial + repairs), got %d", want, chat.calls)
	}
}

type failingChat struct{}

func (failingChat) Chat(_ context.Context, _ llm.Request) (llm.Response, error) {
	return llm.Response{}, errors.New("provider exploded")
}

func TestTextStagesPropagateChatErrors(t *testing.T) {
	f, _ := testForge(failingChat{})
	ctx := context.Background()
	if _, err := f.Score(ctx, domain.ScoreInput{Task: testTask()}); err == nil {
		t.Error("Score must propagate chat errors")
	}
	if _, err := f.Plan(ctx, domain.PlanInput{Task: testTask()}); err == nil {
		t.Error("Plan must propagate chat errors")
	}
	if _, err := f.Spec(ctx, specInputWithFeedback("")); err == nil {
		t.Error("Spec must propagate chat errors")
	}
}

type usageChat struct{ usage llm.Usage }

func (u usageChat) Chat(_ context.Context, _ llm.Request) (llm.Response, error) {
	return llm.Response{Content: `{"score":0.5,"rationale":"ok"}`, Usage: u.usage}, nil
}

// R7: when the provider omits usage the client estimates; the flag must ride
// through to domain.Cost so metrics can mark ₽ numbers as heuristic.
func TestScoreCostEstimationFlag(t *testing.T) {
	f, _ := testForge(usageChat{usage: llm.Usage{PromptTokens: 1000, CompletionTokens: 1000, Estimated: true}})
	res, err := f.Score(context.Background(), domain.ScoreInput{Task: testTask()})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Cost.Estimated {
		t.Fatal("Estimated must propagate from usage")
	}
	if res.Cost.Rubles <= 0 {
		t.Fatalf("demo heuristic price must produce a positive ₽ estimate: %+v", res.Cost)
	}
}

func TestCostFromUsageMath(t *testing.T) {
	c := costFromUsage(llm.Usage{PromptTokens: 2000, CompletionTokens: 1000})
	if c.TokensIn != 2000 || c.TokensOut != 1000 {
		t.Fatalf("tokens not mapped: %+v", c)
	}
	want := DefaultRublesPer1KTokens * 3.0
	if diff := c.Rubles - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("rubles=%v want %v", c.Rubles, want)
	}
	if c.Estimated {
		t.Fatal("exact usage must not be marked estimated")
	}
}
