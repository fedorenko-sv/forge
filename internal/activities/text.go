package activities

import (
	"context"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/llm"
)

// ---------------------------------------------------------------------------
// STUB — WP-3 replaces Score/Plan/Spec with real LLM calls.
// Keep the method signatures (orchestrator.Activities contract) and keep every
// return value passing domain.Validator + the payload budget test.
// Prompt convention: the system prompt MUST start with "FORGE_STAGE:<stage>"
// (llm.NewStageMock and cmd/mockllm dispatch on this marker).
// Real implementation sketch for WP-3:
//
//	var out domain.ScoreResult
//	usage, err := llm.Structured(ctx, f.deps.Chat, llm.Request{
//	    Model: f.deps.Cfg.LLMModel,
//	    Messages: []llm.Message{{Role: llm.RoleSystem, Content: scorePrompt},
//	                             {Role: llm.RoleUser, Content: brief}},
//	    StageHint: domain.StageScore,
//	}, &out)
//	out.Cost = costFromUsage(usage)
// ---------------------------------------------------------------------------

// Score triages the task. STUB: canned, schema-valid result.
func (f *Forge) Score(_ context.Context, in domain.ScoreInput) (domain.ScoreResult, error) {
	f.log.Info("STUB(WP-3) Score", "task", in.Task.ID)
	return domain.ScoreResult{
		Score:     0.8,
		Rationale: "stub: canned triage score, no LLM call",
		Cost:      domain.Cost{Estimated: true},
	}, nil
}

// Plan produces stages + acceptance criteria. STUB: canned, schema-valid result.
func (f *Forge) Plan(_ context.Context, in domain.PlanInput) (domain.PlanResult, error) {
	f.log.Info("STUB(WP-3) Plan", "run", in.RunID)
	return domain.PlanResult{
		Stages: []domain.PlanStage{
			{Name: "hero", Goal: "hero block: cafe name, tagline, hours"},
			{Name: "menu", Goal: "three signature drinks with prices"},
			{Name: "contact", Goal: "address and working feedback form"},
		},
		Criteria: []domain.PlanCriterion{
			{ID: "c1", Text: "Page renders hero, menu and contact sections", Mandatory: true},
			{ID: "c2", Text: "Feedback form shows a thank-you state on submit", Mandatory: true},
		},
		Assumptions: []string{"stub plan: single page, RU copy"},
		Cost:        domain.Cost{Estimated: true},
	}, nil
}

// Spec writes the artifact specification. STUB: canned, schema-valid result.
// When in.Feedback != "" the real implementation must address it explicitly
// (SpecResult.FeedbackApplied) — reject-round contract.
func (f *Forge) Spec(_ context.Context, in domain.SpecInput) (domain.SpecResult, error) {
	f.log.Info("STUB(WP-3) Spec", "run", in.RunID, "feedback_len", len(in.Feedback))
	res := domain.SpecResult{
		Summary: "stub: one-page landing for cafe 'Par'",
		Sections: []domain.SpecSection{
			{Title: "Hero", Body: "name, tagline, hours, address"},
			{Title: "Menu", Body: "three drinks with prices"},
			{Title: "Contact", Body: "address + feedback form (submit shows thank-you)"},
		},
		Cost: domain.Cost{Estimated: true},
	}
	if in.Feedback != "" {
		res.FeedbackApplied = "stub: feedback acknowledged"
	}
	return res, nil
}

// Compile-time use of llm package so WP-3 does not need to touch forge.go.
var _ = llm.DefaultMaxRepairs
