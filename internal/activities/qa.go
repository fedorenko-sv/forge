// File ownership: WP-6 (BrowserQA). Signature is the frozen
// orchestrator.Activities contract.
package activities

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/fedorenko-sv/forge/internal/browser"
	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/qa"
	"github.com/fedorenko-sv/forge/internal/sandbox"
)

// ---------------------------------------------------------------------------
// WP-6 implementation: BrowserQA.
//
// One activity == one browser session (R3): Open(run id) → scripted walk of
// the deployed artifact over the MCP browser tools (screenshots land in
// <WORKSPACE_ROOT>/<run_id>/qa/ as FileRefs, B1) → LLM judge over the
// evidence (JudgeModel, vision ImageRef parts, llm.Structured repair loop)
// → Reconcile recomputes the final pass in code from the mandatory checks →
// Close via defer, idempotent even on failure paths.
//
// B2 heartbeats: an immediate beat per walk step (progress = phase/criterion)
// plus a 12 s ticker goroutine that keeps beating through slow vision-judge
// calls, so Temporal notices a killed worker within HeartbeatTimeout=30s.
//
// MCP endpoint: config.Config is frozen, so the URL knob FORGE_MCP_URL is
// read directly (WP-5 precedent). Deps.Browser stays injectable — unit tests
// plug a fake MCP here without touching the network.
// ---------------------------------------------------------------------------

// envMCPURL overrides the mcpbrowser streamable-HTTP endpoint.
const envMCPURL = "FORGE_MCP_URL"

// qaBrowser resolves the browser seam: injected client first (tests,
// future DI), otherwise a fresh MCP client against mcpbrowser.
func (f *Forge) qaBrowser() browser.Client {
	if f.deps.Browser != nil {
		return f.deps.Browser
	}
	return browser.NewMCPClient(os.Getenv(envMCPURL))
}

// BrowserQA checks the deployed artifact against acceptance criteria and
// returns the code-verified QAReport. Judge/repair errors escalate to the
// workflow's retry policy; a QA FAIL is a normal result, not an error.
func (f *Forge) BrowserQA(ctx context.Context, in domain.QAInput) (domain.QAReport, error) {
	if in.BaseURL == "" {
		return domain.QAReport{}, fmt.Errorf("browser_qa: base_url is required")
	}
	if len(in.Criteria) == 0 {
		return domain.QAReport{}, fmt.Errorf("browser_qa: at least one acceptance criterion is required")
	}
	cl := f.qaBrowser()

	beat := func(details any) { recordHeartbeat(ctx, details) }
	beat(map[string]any{"stage": domain.StageBrowserQA, "run": in.RunID, "phase": "open"})

	if err := cl.Open(ctx, in.RunID); err != nil {
		return domain.QAReport{}, fmt.Errorf("browser_qa open: %w", err)
	}
	// R3: the session must not outlive this activity — defer close with a
	// fresh short ctx so a cancelled activity ctx still tears the session down.
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err := cl.Close(closeCtx); err != nil {
			f.log.Warn("browser_qa close", "run", in.RunID, "err", err)
		}
	}()

	// Heartbeat pump (B2): beats every DefaultHeartbeatInterval with the
	// latest walk/judge progress while the stage body runs.
	var progress atomic.Value
	progress.Store("opened")
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		t := time.NewTicker(sandbox.DefaultHeartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				beat(map[string]any{
					"stage": domain.StageBrowserQA, "run": in.RunID,
					"phase": progress.Load(),
				})
			}
		}
	}()

	ev, err := qa.Walk(ctx, cl, in, func(s qa.Step) {
		p := s.Phase + " " + s.CriterionID
		progress.Store(p)
		beat(map[string]any{"stage": domain.StageBrowserQA, "run": in.RunID, "phase": p, "detail": s.Detail})
	})
	if err != nil {
		return domain.QAReport{}, fmt.Errorf("browser_qa walk: %w", err)
	}
	f.log.Info("browser_qa walk done", "run", in.RunID, "criteria", len(ev.Observations),
		"screenshots", len(ev.Screenshots), "console_errors", len(ev.ConsoleErrors))

	progress.Store("judge")
	judgeCfg := qa.JudgeDeps{Chat: f.deps.Chat}
	if f.deps.Cfg != nil {
		judgeCfg.WorkspaceRoot = f.deps.Cfg.WorkspaceRoot
		if f.deps.Cfg.JudgeModel != "" {
			judgeCfg.Model = f.deps.Cfg.JudgeModel
		}
	}
	modelVerdict, usage, err := qa.Ask(ctx, judgeCfg, in, ev)
	if err != nil {
		return domain.QAReport{}, fmt.Errorf("browser_qa judge: %w", err)
	}
	progress.Store("reconcile")

	verdict := qa.Reconcile(in, ev, modelVerdict)
	verdict.Cost = costFromUsage(usage)

	report := domain.QAReport{
		Verdict:       verdict,
		Screenshots:   ev.Screenshots,
		ConsoleErrors: ev.ConsoleErrors,
	}
	saved, ferr := qa.FitBudget(&report, domain.PayloadBudgetSoft)
	if ferr != nil {
		return domain.QAReport{}, fmt.Errorf("browser_qa payload: %w", ferr)
	}
	if saved > 0 {
		f.log.Warn("browser_qa trimmed report to payload budget", "run", in.RunID, "bytes_saved", saved)
	}
	if err := report.Validate(); err != nil {
		return domain.QAReport{}, fmt.Errorf("browser_qa report: %w", err)
	}
	f.log.Info("browser_qa verdict", "run", in.RunID, "pass", verdict.Pass, "checks", len(verdict.Checks))
	return report, nil
}
