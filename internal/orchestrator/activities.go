// Package orchestrator contains the Temporal workflow (durable brain) and the
// activity contract. HARD RULE (architecture-review R1): this package may
// import only go.temporal.io/sdk, internal/domain and pure stdlib. No time.Now,
// no math/rand, no IO, no globals mutated at run time — everything with side
// effects lives behind the Activities interface and runs as a Temporal activity.
package orchestrator

import (
	"context"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// Activities is the worker-side contract for stage implementations.
// internal/activities implements it; method names ARE the Temporal activity
// names (see domain.Stage* constants). Implementations:
//
//	Score, Plan, Spec            — WP-3 (LLM structured output)
//	Codegen, Deploy              — WP-5 (Codex CLI in sandbox, static serve)
//	BrowserQA                    — WP-6 (go-rod checks + LLM judge)
//	RequestApproval              — WP-7 (approval queue fan-out)
//
// Retry/timeout policy belongs to the workflow (this package), NOT inside the
// implementations — no double retries (architecture-review, Temporal section).
type Activities interface {
	Score(ctx context.Context, in domain.ScoreInput) (domain.ScoreResult, error)
	Plan(ctx context.Context, in domain.PlanInput) (domain.PlanResult, error)
	Spec(ctx context.Context, in domain.SpecInput) (domain.SpecResult, error)
	Codegen(ctx context.Context, in domain.CodegenInput) (domain.CodegenResult, error)
	Deploy(ctx context.Context, in domain.DeployInput) (domain.DeployResult, error)
	BrowserQA(ctx context.Context, in domain.QAInput) (domain.QAReport, error)
	// RequestApproval fans the approval request out to notification channels
	// (web queue, telegram). It does NOT wait for the decision: the decision
	// arrives as the "approval.decided" signal to this workflow.
	// Returns the queue item id.
	RequestApproval(ctx context.Context, in domain.ApprovalRequest) (string, error)
}
