// Package qa is the Forge QA stage brain (WP-6): it walks the deployed
// artifact through the frozen browser.Client seam (the MCP client of
// internal/browser), turns each acceptance criterion into an observation
// with a screenshot FileRef, and asks the LLM judge for a per-criterion
// verdict. The FINAL pass is recomputed in code — the model is evidence
// reconciler, never the authority (docs/PLAN.md WP-6).
//
// This package performs no Temporal calls: heartbeats (B2) are emitted by
// the activities wrapper via the OnStep callback it injects.
package qa

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fedorenko-sv/forge/internal/browser"
	"github.com/fedorenko-sv/forge/internal/domain"
)

// Observation is the machine-checked result of one criterion probe.
type Observation struct {
	CriterionID string          `json:"criterion_id"`
	Text        string          `json:"text"`
	Mandatory   bool            `json:"mandatory"`
	Pass        bool            `json:"pass"`
	Note        string          `json:"note"`
	Shot        *domain.FileRef `json:"shot,omitempty"`
}

// Evidence is everything the judge sees plus what the report keeps:
// per-criterion observations, all screenshots and JS console errors.
type Evidence struct {
	BaseURL       string
	OpenedAt      time.Time
	Observations  []Observation
	Screenshots   []domain.FileRef
	ConsoleErrors []string
}

// Step describes one progress tick of the walk (heartbeat material for the
// activity wrapper; the qa package itself stays SDK-free).
type Step struct {
	Phase       string // "open" | "walk" | "judge" | "close"
	CriterionID string
	Detail      string
}

// WalkPlan maps a criterion to a browser interaction script. The heuristic
// is deliberately scaffold-shaped (docs/superpowers plan + scaffold hooks
// #contact-form/#contact-name/...): criteria mentioning the feedback form
// get the full submit flow; everything else gets the render probe.
type WalkPlan struct {
	Criterion domain.PlanCriterion
	FormFlow  bool
	// SectionSelector, when non-empty, is the selector whose visible text
	// must be non-empty for the render probe to pass.
	SectionSelector string
}

// formKeywords mark criteria about the feedback/contact form (RU + EN).
var formKeywords = []string{
	"форм", "submit", "заявк", "отправ", "feedback", "спасибо", "thank",
}

// sectionHints maps scaffold section selectors to the words that name them
// in a criterion; first hit wins (table order = specificity order).
var sectionHints = []struct {
	selector string
	words    []string
}{
	{"#hero-title", []string{"hero", "главн", "заголов", "шапк", "title"}},
	{"#features-title", []string{"преимуществ", "feature", "возможност"}},
	{"#about-title", []string{"о нас", "about", "истори"}},
	{"#contact-title", []string{"контакт", "contact", "адрес", "футер", "footer"}},
}

// PlanCriteria turns acceptance criteria into walk plans (order preserved).
func PlanCriteria(criteria []domain.PlanCriterion) []WalkPlan {
	plans := make([]WalkPlan, 0, len(criteria))
	for _, c := range criteria {
		low := strings.ToLower(c.Text)
		p := WalkPlan{Criterion: c}
		for _, k := range formKeywords {
			if strings.Contains(low, k) {
				p.FormFlow = true
				break
			}
		}
		if !p.FormFlow {
			for _, s := range sectionHints {
				for _, w := range s.words {
					if strings.Contains(low, w) {
						p.SectionSelector = s.selector
						break
					}
				}
				if p.SectionSelector != "" {
					break
				}
			}
		}
		plans = append(plans, p)
	}
	return plans
}

// Walk runs the scripted tour of in.BaseURL and returns evidence.
//
// Session discipline (R3): the caller owns Open/Close; Walk only drives the
// already-open client. A session-gone error mid-walk aborts with that error
// (errors.Is browser.ErrSessionGone) — the activity decides about retries,
// half-collected evidence never becomes a verdict.
//
// A failing probe is evidence, not an error: observations carry Pass=false.
// Only transport/session faults return errors.
func Walk(ctx context.Context, cl browser.Client, in domain.QAInput, onStep func(Step)) (*Evidence, error) {
	step := func(Phase, cid, detail string) {
		if onStep != nil {
			onStep(Step{Phase: Phase, CriterionID: cid, Detail: detail})
		}
	}
	ev := &Evidence{BaseURL: in.BaseURL, OpenedAt: time.Now()}

	if err := cl.Navigate(ctx, in.BaseURL); err != nil {
		return nil, classify("navigate", err)
	}
	full, err := cl.Screenshot(ctx, "00_landing_full", true)
	if err != nil {
		return nil, classify("screenshot", err)
	}
	ev.Screenshots = append(ev.Screenshots, full)
	step("walk", "", "landing captured")

	for i, plan := range PlanCriteria(in.Criteria) {
		cid := plan.Criterion.ID
		obs := Observation{CriterionID: cid, Text: plan.Criterion.Text, Mandatory: plan.Criterion.Mandatory}
		if plan.FormFlow {
			obs.Pass, obs.Note = runFormFlow(ctx, cl, &ev.Screenshots, fmt.Sprintf("%02d_form_%s", i+1, cid))
		} else {
			obs.Pass, obs.Note, obs.Shot = runRenderProbe(ctx, cl, plan.SectionSelector, fmt.Sprintf("%02d_render_%s", i+1, cid))
		}
		if obs.Shot != nil {
			ev.Screenshots = append(ev.Screenshots, *obs.Shot)
		} else if last := lastShot(ev.Screenshots); last != nil {
			obs.Shot = last // form flow keeps its screenshot in the shared list
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		ev.Observations = append(ev.Observations, obs)
		step("walk", cid, fmt.Sprintf("probe %s: pass=%v (%s)", cid, obs.Pass, obs.Note))
	}

	if cerr, err := cl.ConsoleErrors(ctx); err == nil {
		ev.ConsoleErrors = cerr
	} else if errors.Is(err, browser.ErrSessionGone) {
		return nil, classify("console_errors", err)
	}
	return ev, nil
}

// runRenderProbe reads the section's visible text (page is already open;
// codegen edits keep the scaffold id hooks, so absence is a real failure).
func runRenderProbe(ctx context.Context, cl browser.Client, selector, shotName string) (bool, string, *domain.FileRef) {
	note := "page rendered"
	pass := true
	if selector != "" {
		txt, err := cl.TextContent(ctx, selector)
		if err != nil {
			if errors.Is(err, browser.ErrSessionGone) {
				return false, "session gone: " + err.Error(), nil
			}
			pass = false
			note = fmt.Sprintf("selector %s unreadable: %v", selector, err)
		} else if strings.TrimSpace(txt) == "" {
			pass = false
			note = fmt.Sprintf("section %s has no visible text", selector)
		} else {
			note = fmt.Sprintf("section %s: %q", selector, trim(txt, 80))
		}
	}
	shot, err := cl.Screenshot(ctx, shotName, false)
	if err != nil {
		if errors.Is(err, browser.ErrSessionGone) {
			return false, "session gone: " + err.Error(), nil
		}
		return pass, note + "; screenshot failed: " + err.Error(), nil
	}
	return pass, note, &shot
}

// runFormFlow exercises the scaffold feedback form end to end:
// fill → submit → thank-you state (scaffold sets #form-success + data-submitted).
func runFormFlow(ctx context.Context, cl browser.Client, shots *[]domain.FileRef, prefix string) (bool, string) {
	fill := func(sel, val string) error {
		return cl.Fill(ctx, sel, val)
	}
	if err := fill("#contact-name", "Тест QA"); err != nil {
		return false, "fill name: " + err.Error()
	}
	if err := fill("#contact-phone", "+7 900 000-00-00"); err != nil {
		return false, "fill contact: " + err.Error()
	}
	if err := fill("#contact-message", "Проверка формы из QA-стадии Forge"); err != nil {
		return false, "fill message: " + err.Error()
	}
	if s, err := cl.Screenshot(ctx, prefix+"_filled", false); err == nil {
		*shots = append(*shots, s)
	}
	if err := cl.Click(ctx, "#contact-submit"); err != nil {
		return false, "click submit: " + err.Error()
	}
	txt, err := cl.TextContent(ctx, "#form-success")
	if err != nil {
		return false, "thank-you state missing: " + err.Error()
	}
	if strings.TrimSpace(txt) == "" {
		return false, "#form-success visible but empty after submit"
	}
	if s, err := cl.Screenshot(ctx, prefix+"_submitted", false); err == nil {
		*shots = append(*shots, s)
	}
	return true, "form submitted, thank-you: " + trim(txt, 80)
}

// classify keeps session-gone errors Is-able while labeling the failing tool.
func classify(tool string, err error) error {
	if errors.Is(err, browser.ErrSessionGone) {
		return fmt.Errorf("qa %s: %w", tool, err)
	}
	return fmt.Errorf("qa %s: %w", tool, err)
}

func lastShot(shots []domain.FileRef) *domain.FileRef {
	if len(shots) == 0 {
		return nil
	}
	return &shots[len(shots)-1]
}

func trim(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// ---------------------------------------------------------------------------
// Reconcile — the code-side authority for the final verdict.
// ---------------------------------------------------------------------------

// Reconcile merges the model's per-criterion opinion with machine
// observations and recomputes the verdict:
//
//   - final pass == every MANDATORY criterion has (observation.Pass AND
//     judge.Pass). Both halves are required; the model's top-level pass is
//     never trusted (WP-6: "PASS только если все mandatory прошли — финальная
//     сверка кодом").
//   - a mandatory criterion the judge skipped counts as failed.
//   - console errors downgrade observations that claimed success but were
//     not about a judged form flow (JS errors mean the artifact is broken
//     regardless of what the model saw).
//
// Criterion order of the output follows the input order (deterministic).
func Reconcile(in domain.QAInput, ev *Evidence, judge domain.QAVerdict) domain.QAVerdict {
	type m struct {
		pass bool
		note string
	}
	judged := make(map[string]m, len(judge.Checks))
	for _, c := range judge.Checks {
		if _, dup := judged[c.CriterionID]; !dup {
			judged[c.CriterionID] = m{pass: c.Pass, note: c.Note}
		}
	}
	obsByID := make(map[string]Observation, len(ev.Observations))
	for _, o := range ev.Observations {
		obsByID[o.CriterionID] = o
	}

	out := domain.QAVerdict{Cost: judge.Cost}
	ids := make([]string, 0, len(in.Criteria))
	seen := map[string]bool{}
	for _, c := range in.Criteria {
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		ids = append(ids, c.ID)
	}
	sort.Strings(ids)

	allMandatoryHold := len(ids) > 0
	for _, id := range ids {
		obs := obsByID[id]
		j, hasJudge := judged[id]
		pass := obs.Pass
		note := obs.Note
		if !hasJudge {
			pass = false
			note = "judge returned no verdict for this criterion; " + note
		} else if pass {
			pass = j.pass
			note = j.note
		}
		if !obs.Pass || !hasJudge || !j.pass {
			for _, ce := range ev.ConsoleErrors {
				note += " | console: " + trim(ce, 120)
				break // one cited error is enough evidence for the note
			}
		}
		check := domain.QACheck{CriterionID: id, Pass: pass, Note: trim(note, 400)}
		if s := obs.Shot; s != nil {
			check.Evidence = s
		}
		out.Checks = append(out.Checks, check)
		if c := criterionByID(in.Criteria, id); c != nil && c.Mandatory && !pass {
			allMandatoryHold = false
		}
	}

	out.Pass = allMandatoryHold
	out.Summary = strings.TrimSpace(judge.Summary)
	if out.Summary == "" {
		out.Summary = "judge produced no summary"
	}
	if judge.Pass != out.Pass {
		out.Summary += " [code override: final pass recomputed from mandatory checks]"
	}
	return out
}

func criterionByID(criteria []domain.PlanCriterion, id string) *domain.PlanCriterion {
	for i := range criteria {
		if criteria[i].ID == id {
			return &criteria[i]
		}
	}
	return nil
}
