package orchestrator

import (
	"fmt"
	"time"

	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/workflow"

	"github.com/fedorenko-sv/forge/internal/domain"
)

const (
	// SignalApprovalDecided carries domain.ApprovalDecision; first delivery wins,
	// duplicates are drained (architecture-review R8).
	SignalApprovalDecided = "approval.decided"
	// WorkflowIDPrefix: run id == workflow id ("forge-run-<task-id>"), never
	// generated inside workflow code (determinism).
	WorkflowIDPrefix = "forge-run"

	DefaultMaxAutoRegens = 2
	DefaultMaxRejects    = 2
)

// TextActivityOptions: short LLM stages. Bounded retries at this layer only.
func TextActivityOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: 2 * time.Minute,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    2 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    3,
		},
	}
}

// LongActivityOptions: codegen / browser QA. Heartbeat is mandatory in these
// activities (10–15 s period) so worker death is detected in ~30 s, not after
// StartToClose — the kill-demo contract (architecture-review B2).
func LongActivityOptions() workflow.ActivityOptions {
	return workflow.ActivityOptions{
		StartToCloseTimeout: 15 * time.Minute,
		HeartbeatTimeout:    30 * time.Second,
		RetryPolicy: &temporal.RetryPolicy{
			InitialInterval:    10 * time.Second,
			BackoffCoefficient: 2.0,
			MaximumInterval:    time.Minute,
			MaximumAttempts:    2,
		},
	}
}

// ApprovalWaitTimeout bounds how long the pipeline blocks on a human decision.
// Design allows up to a day of waiting; timeout keeps the run visible.
const ApprovalWaitTimeout = 24 * time.Hour

// ForgePipeline is the whole run: score → plan → (spec → codegen → deploy →
// browser_qa)* → approval, with the fixed fail routing settled in the design:
//   - QA fail        → bounded auto-regeneration of codegen (same spec)
//   - human reject   → re-entry at spec with feedback (bounded rounds)
//
// Infra failures (retries exhausted) return an error → Temporal marks the run
// failed; per-attempt detail lives in the registry and Temporal history.
// Business outcomes (QA budget spent, reject limit hit, approved) are results,
// not errors.
func ForgePipeline(ctx workflow.Context, in domain.WorkflowInput) (domain.RunOutcome, error) {
	if err := in.Validate(); err != nil {
		return domain.RunOutcome{}, fmt.Errorf("workflow input: %w", err)
	}
	runID := workflow.GetInfo(ctx).WorkflowExecution.ID
	logger := workflow.GetLogger(ctx)
	rc := domain.RunContext{RunID: runID, TaskID: in.Task.ID}

	maxRegens := in.MaxAutoRegens
	if maxRegens <= 0 {
		maxRegens = DefaultMaxAutoRegens
	}
	maxRejects := in.MaxRejects
	if maxRejects <= 0 {
		maxRejects = DefaultMaxRejects
	}

	out := domain.RunOutcome{RunID: runID, Status: domain.StatusRunning}
	textOpts, longOpts := TextActivityOptions(), LongActivityOptions()

	// ---- triage & plan (run once per workflow, not per reject round) ----
	var score domain.ScoreResult
	if err := runStage(ctx, &out, textOpts, domain.StageScore, &score, domain.ScoreInput{Task: in.Task}); err != nil {
		return out, fmt.Errorf("stage %s: %w", domain.StageScore, err)
	}
	var plan domain.PlanResult
	if err := runStage(ctx, &out, textOpts, domain.StagePlan, &plan,
		domain.PlanInput{RunContext: rc, Task: in.Task, Score: score}); err != nil {
		return out, fmt.Errorf("stage %s: %w", domain.StagePlan, err)
	}

	specFeedback := "" // human reject feedback; empty on first round
	for {
		var spec domain.SpecResult
		if err := runStage(ctx, &out, textOpts, domain.StageSpec, &spec,
			domain.SpecInput{RunContext: rc, Task: in.Task, Plan: plan, Feedback: specFeedback}); err != nil {
			return out, fmt.Errorf("stage %s: %w", domain.StageSpec, err)
		}
		if specFeedback != "" {
			out.SpecFeedbacks = append(out.SpecFeedbacks, specFeedback)
		}

		// ---- codegen → deploy → QA with bounded auto-regeneration ----
		var (
			deploy domain.DeployResult
			report domain.QAReport
		)
		passed := false
		for regen := 0; ; regen++ {
			var codegen domain.CodegenResult
			if err := runStage(ctx, &out, longOpts, domain.StageCodegen, &codegen,
				domain.CodegenInput{RunContext: rc, Plan: plan, Spec: spec, Feedback: specFeedback}); err != nil {
				return out, fmt.Errorf("stage %s: %w", domain.StageCodegen, err)
			}
			if err := runStage(ctx, &out, longOpts, domain.StageDeploy, &deploy,
				domain.DeployInput{RunContext: rc, Artifact: codegen.Artifact, Entry: codegen.Entry}); err != nil {
				return out, fmt.Errorf("stage %s: %w", domain.StageDeploy, err)
			}
			if err := runStage(ctx, &out, longOpts, domain.StageBrowserQA, &report,
				domain.QAInput{RunContext: rc, BaseURL: deploy.BaseURL, Criteria: plan.Criteria}); err != nil {
				return out, fmt.Errorf("stage %s: %w", domain.StageBrowserQA, err)
			}
			out.BaseURL = deploy.BaseURL
			if report.Verdict.Pass {
				passed = true
				break
			}
			if regen >= maxRegens {
				out.Status = domain.StatusFailedQA
				logger.Warn("QA budget spent", "run_id", runID, "regens", regen, "summary", report.Verdict.Summary)
				return out, nil
			}
			out.AutoRegens++
			// Settled routing: QA fail regenerates codegen with verdict feedback
			// (spec is NOT regenerated here; that path is human-reject only).
			specFeedback = report.Verdict.FeedbackText()
			logger.Info("QA failed, regenerating codegen",
				"run_id", runID, "attempt", regen+1, "feedback", specFeedback)
		}
		if !passed {
			return out, nil
		}
		specFeedback = "" // consumed by regeneration path above; round is clean now

		// ---- approval gate (HITL signal) ----
		var queueID string
		qaPassed := 0
		for _, c := range report.Verdict.Checks {
			if c.Pass {
				qaPassed++
			}
		}
		approvalIn := domain.ApprovalRequest{
			RunID:   runID,
			TaskID:  in.Task.ID,
			BaseURL: out.BaseURL,
			Summary: report.Verdict.Summary,
			// WP-10 (integration glue): the human card is built from the
			// queue row, so brief + QA evidence ride along here.
			Brief:          in.Task.Brief,
			ScreenshotPath: firstQAScreenshot(report),
			QAPassed:       qaPassed,
			QATotal:        len(report.Verdict.Checks),
			CostRubles:     out.Cost.Rubles,
			Attempts:       len(out.Stages),
		}
		if err := runStage(ctx, &out, textOpts, domain.StageRequestApproval, &queueID, approvalIn); err != nil {
			return out, fmt.Errorf("stage %s: %w", domain.StageRequestApproval, err)
		}
		out.Status = domain.StatusAwaitingApproval
		logger.Info("awaiting approval", "run_id", runID, "queue_item", queueID)

		decision, got := awaitApprovalDecision(ctx)
		if !got {
			// Signal never arrived (workflow cancelled/timed out upstream).
			out.Status = domain.StatusAwaitingApproval
			return out, temporal.NewApplicationError("approval wait aborted", "ApprovalTimeout")
		}
		out.Decision = &decision

		if decision.Approved {
			out.Status = domain.StatusDone
			logger.Info("approved", "run_id", runID, "by", decision.DecidedBy)
			return out, nil
		}

		out.RejectRounds++
		if out.RejectRounds > maxRejects {
			out.Status = domain.StatusFailedExhausted
			logger.Warn("reject limit exhausted", "run_id", runID, "rejects", out.RejectRounds)
			return out, nil
		}
		// Settled routing: reject with feedback re-enters spec→codegen→QA.
		out.Status = domain.StatusRunning
		specFeedback = decision.Feedback
		logger.Info("rejected, re-entering at spec",
			"run_id", runID, "round", out.RejectRounds, "feedback", specFeedback)
	}
}

// firstQAScreenshot returns the run-relative path of the first QA screenshot
// (WP-10 photo card evidence), "" when the report carries none. Pure and
// deterministic — safe inside workflow code.
func firstQAScreenshot(report domain.QAReport) string {
	if len(report.Screenshots) == 0 {
		return ""
	}
	return report.Screenshots[0].RelPath
}

// awaitApprovalDecision blocks for the first approval.decided signal and drains
// duplicates (web + telegram double-send, R8). ok=false when the workflow
// context is done before any decision arrives.
func awaitApprovalDecision(ctx workflow.Context) (domain.ApprovalDecision, bool) {
	sig := workflow.GetSignalChannel(ctx, SignalApprovalDecided)
	var decision domain.ApprovalDecision
	ok, _ := sig.ReceiveWithTimeout(ctx, ApprovalWaitTimeout, &decision)
	if !ok {
		return domain.ApprovalDecision{}, false
	}
	var dup domain.ApprovalDecision
	for sig.ReceiveAsync(&dup) {
		// first decision wins; later ones are dropped by contract
	}
	return decision, true
}

// runStage executes one activity by registered name, records the outcome in the
// RunOutcome summary and accumulates cost. Deterministic: time comes from
// workflow.Now, activity errors are recorded, not swallowed.
//
// Attempt counts are not visible to workflow code in SDK v1.53; exact attempt
// numbers per stage live in the registry (written by the activity interceptor,
// WP-8) — StageRun.Attempt is filled as 0 from the workflow side.
func runStage[T any](ctx workflow.Context, out *domain.RunOutcome, opts workflow.ActivityOptions, stage string, res *T, in any) error {
	actCtx := workflow.WithActivityOptions(ctx, opts)
	start := workflow.Now(ctx)
	err := workflow.ExecuteActivity(actCtx, stage, in).Get(ctx, res)
	rec := domain.StageRun{
		RunID:     out.RunID,
		Stage:     stage,
		StartedAt: start,
		EndedAt:   workflow.Now(ctx),
	}
	if err != nil {
		rec.Status = domain.StageFailed
		rec.Error = err.Error()
		out.Stages = append(out.Stages, rec)
		return err
	}
	rec.Status = domain.StageSucceeded
	if c, ok := stageCost(res); ok {
		rec.Cost = c
		out.Cost = out.Cost.Add(c)
	}
	out.Stages = append(out.Stages, rec)
	return nil
}

// stageCost extracts the Cost field from stage result types.
func stageCost(v any) (domain.Cost, bool) {
	switch t := v.(type) {
	case *domain.ScoreResult:
		return t.Cost, true
	case *domain.PlanResult:
		return t.Cost, true
	case *domain.SpecResult:
		return t.Cost, true
	case *domain.CodegenResult:
		return t.Cost, true
	case *domain.QAReport:
		return t.Verdict.Cost, true
	default:
		return domain.Cost{}, false
	}
}
