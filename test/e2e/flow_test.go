//go:build e2e

// Happy-path scenarios on the live contour (WP-9):
//
//	TestE2EApproveFlow — POST /api/tasks → … → awaiting_approval (shared pg
//	   queue visible from the test process) → approve via the webui handler →
//	   RunOutcome{status:done}; deployed artifact verified over HTTP.
//	TestE2ERejectRound2 — reject with feedback via webui → the workflow
//	   re-enters at Spec with the feedback → second awaiting_approval →
//	   approve via a raw Temporal signal → done with RejectRounds==1.

package e2e

import (
	"strings"
	"testing"
	"time"

	"github.com/fedorenko-sv/forge/internal/domain"
)

const (
	awaitApprovalWithin = 6 * time.Minute
	round2Within        = 6 * time.Minute
	outcomeWithin       = 8 * time.Minute
)

// awaitItem returns the pending queue entry for the run (must exist).
func awaitItem(t *testing.T, runID string) domain.ApprovalRequest {
	t.Helper()
	for _, it := range pgPending(t) {
		if it.RunID == runID {
			return it
		}
	}
	t.Fatalf("pending approval for %s vanished", runID)
	return domain.ApprovalRequest{}
}

func TestE2EApproveFlow(t *testing.T) {
	t0 := time.Now()
	_, runID := postTask(t, "лендинг для кофейни «Пар»")

	waitPending(t, runID, awaitApprovalWithin)
	item := awaitItem(t, runID)
	if item.BaseURL == "" {
		t.Fatal("approval request has no BaseURL")
	}
	if !strings.Contains(item.BaseURL, "host.docker.internal:8095/") {
		t.Errorf("BaseURL should use the container-reachable deploy base, got %q", item.BaseURL)
	}
	html := fetchArtifact(t, item.BaseURL)
	if !strings.Contains(html, "<html") {
		t.Error("artifact is not an html document")
	}
	if strings.Contains(html, "Название компании") {
		t.Error("artifact brand placeholder was not replaced by fake codegen")
	}

	// Decision channel #1: the webui handler over the shared pg queue.
	decideWeb(t, runID, "approve", "")
	if err := waitFor("queue item consumed", 2*time.Minute, func() (bool, error) {
		return !pendingHas(t, runID), nil
	}); err != nil {
		t.Fatalf("%v", err)
	}

	out := awaitOutcome(t, runID, outcomeWithin)
	wall := time.Since(t0).Round(time.Second)

	if out.Status != domain.StatusDone {
		t.Errorf("status = %s, want done", out.Status)
	}
	if out.Decision == nil || !out.Decision.Approved || out.Decision.DecidedBy != "web" {
		t.Errorf("decision = %+v, want approved by web", out.Decision)
	}
	if len(out.Stages) != 7 {
		t.Errorf("stages = %d, want 7 (score/plan/spec/codegen/deploy/qa/approval): %+v", len(out.Stages), out.Stages)
	}
	if out.Cost.Rubles <= 0 || !out.Cost.Estimated {
		t.Errorf("cost = %+v, want >0 and estimated (mock usage)", out.Cost)
	}
	t.Logf("RESULT approve: run=%s status=done wall=%s cost=%.3f₽ tokens(in/out)=%d/%d regens=%d rejects=%d",
		runID, wall, out.Cost.Rubles, out.Cost.TokensIn, out.Cost.TokensOut, out.AutoRegens, out.RejectRounds)
}

func TestE2ERejectRound2(t *testing.T) {
	t0 := time.Now()
	const feedback = "добавь абзац про обжарку зёрен и сделай кнопку CTA темнее"

	_, runID := postTask(t, "лендинг для кофейни «Пар» (reject-round-2 e2e)")
	waitPending(t, runID, awaitApprovalWithin)

	// Decision #1: reject with feedback — must re-enter the loop at Spec.
	decideWeb(t, runID, "reject", feedback)
	if err := waitFor("round-1 queue item consumed", 2*time.Minute, func() (bool, error) {
		return !pendingHas(t, runID), nil
	}); err != nil {
		t.Fatalf("%v", err)
	}

	// Round 2: spec(feedback) → codegen → deploy → qa → approval again.
	waitPending(t, runID, round2Within)
	item := awaitItem(t, runID)
	if item.BaseURL == "" {
		t.Error("round-2 approval request lost its BaseURL")
	}

	// Decision channel #2: raw Temporal signal (first-signal-wins, R8).
	signalApprove(t, runID, "e2e-signal")
	out := awaitOutcome(t, runID, outcomeWithin)
	wall := time.Since(t0).Round(time.Second)

	if out.Status != domain.StatusDone {
		t.Errorf("status = %s, want done", out.Status)
	}
	if out.RejectRounds != 1 {
		t.Errorf("reject_rounds = %d, want 1", out.RejectRounds)
	}
	if len(out.SpecFeedbacks) != 1 || !strings.Contains(out.SpecFeedbacks[0], feedback) {
		t.Errorf("spec_feedbacks = %q, want exactly the human feedback", out.SpecFeedbacks)
	}
	if out.Decision == nil || !out.Decision.Approved {
		t.Errorf("decision = %+v, want approved", out.Decision)
	}
	if len(out.Stages) != 12 {
		t.Errorf("stages = %d, want 12 (7 + spec/codegen/deploy/qa/approval round 2)", len(out.Stages))
	}
	t.Logf("RESULT reject-round2: run=%s status=done wall=%s rejects=%d spec_feedback=%q cost=%.3f₽",
		runID, wall, out.RejectRounds, out.SpecFeedbacks[0], out.Cost.Rubles)
}
