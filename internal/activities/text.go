// Package-level file ownership: WP-3 (Score/Plan/Spec). Signatures are the
// frozen orchestrator.Activities contract.
package activities

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/llm"
)

// ---------------------------------------------------------------------------
// Text stages (WP-3). Each stage is one llm.Structured turn over Deps.Chat:
// embedded system prompt carrying the FORGE_STAGE marker + rendered user
// prompt; JSON mode is only a hint — schema checking is ours (R2). Retry and
// timeout policy belong to the workflow, never here (no double retries).
// ---------------------------------------------------------------------------

// Prompt files are embedded so the worker binary never depends on cwd.
// Each file MUST start with the line "FORGE_STAGE:<stage>" — llm.NewStageMock
// and cmd/mockllm dispatch canned fixtures on that marker, which is what keeps
// the offline demo path (go run ./cmd/mockllm) working.
//
//go:embed prompts/score.md prompts/plan.md prompts/spec.md
var stagePrompts embed.FS

var (
	scoreSystemPrompt = mustReadPrompt("prompts/score.md")
	planSystemPrompt  = mustReadPrompt("prompts/plan.md")
	specSystemPrompt  = mustReadPrompt("prompts/spec.md")
)

func mustReadPrompt(path string) string {
	b, err := stagePrompts.ReadFile(path)
	if err != nil {
		panic("activities: embedded prompt missing: " + path)
	}
	return strings.TrimSpace(string(b))
}

// DefaultRublesPer1KTokens is a heuristic price used until the operator
// supplies the real MOST tariff; per architecture-review economics the ₽
// column is an estimate (R7). Override with FORGE_PRICE_RUBLES_PER_1K.
const DefaultRublesPer1KTokens = 0.3

func priceRublesPer1K() float64 {
	if v, err := strconv.ParseFloat(os.Getenv("FORGE_PRICE_RUBLES_PER_1K"), 64); err == nil && v > 0 {
		return v
	}
	return DefaultRublesPer1KTokens
}

// costFromUsage maps provider usage into the domain Cost contract: tokens are
// exact when the provider returned usage and Estimated propagates its
// heuristic flag; Rubles is the configured heuristic rate above.
func costFromUsage(u llm.Usage) domain.Cost {
	return domain.Cost{
		TokensIn:  int64(u.PromptTokens),
		TokensOut: int64(u.CompletionTokens),
		Rubles:    priceRublesPer1K() * float64(u.PromptTokens+u.CompletionTokens) / 1000.0,
		Estimated: u.Estimated,
	}
}

// textModel is the cheap-text model from config; Deps without Cfg occurs only
// in unit tests, hence the config.Load() default fallback.
func (f *Forge) textModel() string {
	if f.deps.Cfg != nil && f.deps.Cfg.LLMModel != "" {
		return f.deps.Cfg.LLMModel
	}
	return "mock-model"
}

// askStage runs one structured turn. It is a package-level generic (Go
// methods cannot take type parameters) so llm.Structured receives the concrete
// *domain.X pointer and its Validate() actually runs.
func askStage[T any](ctx context.Context, chat llm.Chat, model, stage, systemPrompt, userPrompt string, out *T) (llm.Usage, error) {
	return llm.Structured(ctx, chat, llm.Request{
		Model: model,
		Messages: []llm.Message{
			{Role: llm.RoleSystem, Content: systemPrompt},
			{Role: llm.RoleUser, Content: userPrompt},
		},
		StageHint: stage,
	}, out)
}

// Score triages the task: structured score in [0,1], red flags, rationale.
func (f *Forge) Score(ctx context.Context, in domain.ScoreInput) (domain.ScoreResult, error) {
	var out domain.ScoreResult
	usage, err := askStage(ctx, f.deps.Chat, f.textModel(), domain.StageScore, scoreSystemPrompt, scoreUserPrompt(in), &out)
	if err != nil {
		return domain.ScoreResult{}, fmt.Errorf("score stage: %w", err)
	}
	out.Cost = costFromUsage(usage)
	f.log.Info("score done", "task", in.Task.ID, "score", out.Score, "estimated", out.Cost.Estimated)
	return out, nil
}

// Plan turns the task plus triage score into artifact blocks and browser-
// checkable acceptance criteria.
func (f *Forge) Plan(ctx context.Context, in domain.PlanInput) (domain.PlanResult, error) {
	var out domain.PlanResult
	usage, err := askStage(ctx, f.deps.Chat, f.textModel(), domain.StagePlan, planSystemPrompt, planUserPrompt(in), &out)
	if err != nil {
		return domain.PlanResult{}, fmt.Errorf("plan stage: %w", err)
	}
	out.Cost = costFromUsage(usage)
	f.log.Info("plan done", "run", in.RunID, "stages", len(out.Stages), "criteria", len(out.Criteria))
	return out, nil
}

// Spec writes the builder specification. Reject-round contract: when
// in.Feedback is non-empty it is injected into the prompt as mandatory, and
// FeedbackApplied is guaranteed non-empty even if the model ignored the field
// (audit trail for the reject loop must never be blank).
func (f *Forge) Spec(ctx context.Context, in domain.SpecInput) (domain.SpecResult, error) {
	var out domain.SpecResult
	usage, err := askStage(ctx, f.deps.Chat, f.textModel(), domain.StageSpec, specSystemPrompt, specUserPrompt(in), &out)
	if err != nil {
		return domain.SpecResult{}, fmt.Errorf("spec stage: %w", err)
	}
	if in.Feedback != "" && out.FeedbackApplied == "" {
		out.FeedbackApplied = "Feedback restated verbatim (model left feedback_applied empty): " + truncateRunes(in.Feedback, 400)
	}
	out.Cost = costFromUsage(usage)
	f.log.Info("spec done", "run", in.RunID, "sections", len(out.Sections), "has_feedback", in.Feedback != "")
	return out, nil
}

// ---- user-prompt builders ----------------------------------------------------

func scoreUserPrompt(in domain.ScoreInput) string {
	var b strings.Builder
	writeTaskHeader(&b, in.Task)
	fmt.Fprintf(&b, "Brief:\n%s\n", in.Task.Brief)
	return b.String()
}

func planUserPrompt(in domain.PlanInput) string {
	var b strings.Builder
	writeTaskHeader(&b, in.Task)
	fmt.Fprintf(&b, "Brief:\n%s\n\n", in.Task.Brief)
	fmt.Fprintf(&b, "Triage score: %.2f — %s\n", in.Score.Score, in.Score.Rationale)
	if len(in.Score.RedFlags) > 0 {
		fmt.Fprintf(&b, "Red flags: %s\n", strings.Join(in.Score.RedFlags, "; "))
	}
	return b.String()
}

func specUserPrompt(in domain.SpecInput) string {
	// MarshalIndent cannot fail for the plain-data PlanResult; on the
	// unreachable error we simply omit the plan block rather than fail.
	planJSON, err := json.MarshalIndent(in.Plan, "", "  ")
	if err != nil {
		planJSON = []byte("{}")
	}
	var b strings.Builder
	writeTaskHeader(&b, in.Task)
	fmt.Fprintf(&b, "Brief:\n%s\n\nPlan (JSON):\n%s\n", in.Task.Brief, planJSON)
	if in.Feedback != "" {
		fmt.Fprintf(&b, "\nHUMAN REVIEW FEEDBACK (обязательно к применению):\n%s\n", in.Feedback)
	}
	return b.String()
}

// writeTaskHeader emits id/kind/labels; labels are sorted so the prompt is
// byte-stable across runs (provider caches and repair turns stay comparable).
func writeTaskHeader(b *strings.Builder, t domain.Task) {
	fmt.Fprintf(b, "Task id: %s\nKind: %s\n", t.ID, t.Kind)
	if len(t.Labels) > 0 {
		for _, k := range slices.Sorted(maps.Keys(t.Labels)) {
			fmt.Fprintf(b, "Label %s: %s\n", k, t.Labels[k])
		}
	}
}

// truncateRunes cuts s to at most n runes at a rune boundary.
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
