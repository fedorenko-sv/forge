package activities

import (
	"context"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// ---------------------------------------------------------------------------
// STUB — WP-6 replaces BrowserQA.
//
// BrowserQA contract (architecture-review R3 + settled decisions):
//   - ONE activity = ONE CDP session: browser.Client Open → run checks against
//     in.BaseURL and in.Criteria → screenshots into the run workspace →
//     Close. Never spread browser state across activities.
//   - checks: deterministic assertions via f.deps.Browser (MCP tools), then
//     the LLM judge (llm.Structured with QAVerdict + screenshot ImageRefs)
//     reconciles evidence with criteria. Judge verdict is the truth.
//   - MUST heartbeat every 10–15 s (B2); screenshots saved as
//     workspace-relative FileRefs in QAReport.Screenshots, never inline.
// ---------------------------------------------------------------------------

// BrowserQA checks the deployed artifact against acceptance criteria.
// STUB: canned passing verdict, no browser is touched.
func (f *Forge) BrowserQA(_ context.Context, in domain.QAInput) (domain.QAReport, error) {
	f.log.Warn("STUB(WP-6) BrowserQA — no browser ran, canned PASS", "run", in.RunID, "url", in.BaseURL)
	report := domain.QAReport{
		Verdict: domain.QAVerdict{
			Pass:    true,
			Summary: "stub: canned pass without checks",
			Cost:    domain.Cost{Estimated: true},
		},
	}
	for _, c := range in.Criteria {
		report.Verdict.Checks = append(report.Verdict.Checks, domain.QACheck{
			CriterionID: c.ID,
			Pass:        true,
			Note:        "stub: not checked",
		})
	}
	return report, nil
}
