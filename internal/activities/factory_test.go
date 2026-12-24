// WP-3 factory wiring tests: activities.New defaults + the neighbouring WP
// stubs (WP-5/6/7) must stay intact and contract-valid.
package activities

import (
	"context"
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/approval"
	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
)

func TestNewAppliesDefaults(t *testing.T) {
	var a orchestrator.Activities = New(Deps{Cfg: &config.Config{WorkspaceRoot: t.TempDir()}}, quietLog())
	// No Chat injected → New wires llm.NewStageMock(), so the offline demo
	// contract answers and the WP-3 pipeline runs with zero config.
	res, err := a.Score(context.Background(), domain.ScoreInput{Task: testTask()})
	if err != nil {
		t.Fatalf("default Chat wiring failed: %v", err)
	}
	if res.Score <= 0 || res.Cost.TokensIn == 0 {
		t.Fatalf("default Chat returned no fixture result: %+v", res)
	}
}

// Neighbour-package guard (DoD: no stub from another WP was deleted or broken):
// Codegen/Deploy stay schema-valid canned results, BrowserQA returns a canned
// PASS, RequestApproval enqueues into the in-memory queue.
func TestOtherWPStubsRemainIntact(t *testing.T) {
	cfg := &config.Config{WorkspaceRoot: t.TempDir(), DeployBase: "http://localhost:8095/"}
	q := approval.NewMem()
	f := New(Deps{Cfg: cfg, Queue: q}, quietLog())
	ctx := context.Background()
	rc := domain.RunContext{RunID: "run-9", TaskID: "t9"}

	// WP-5 is no longer a stub: run the real fake-runner path instead of
	// asserting a panic — the guard now checks that the neighbour stays
	// contract-valid, stubbed or implemented.
	t.Setenv("FORGE_CODEGEN_FAKE", "1")
	codegen, err := f.Codegen(ctx, domain.CodegenInput{RunContext: rc})
	if err != nil {
		t.Fatalf("WP-5 Codegen (fake runner): %v", err)
	}
	if err := codegen.Validate(); err != nil {
		t.Errorf("WP-5 Codegen output invalid: %v", err)
	}

	deploy, err := f.Deploy(ctx, domain.DeployInput{RunContext: rc, Artifact: codegen.Artifact, Entry: codegen.Entry})
	if err != nil {
		t.Fatalf("WP-5 Deploy: %v", err)
	}
	if err := deploy.Validate(); err != nil {
		t.Errorf("WP-5 Deploy output invalid: %v", err)
	}
	if !strings.Contains(deploy.BaseURL, "run-9") {
		t.Errorf("deploy BaseURL=%q must reference the run id", deploy.BaseURL)
	}

	// WP-6 replaced the canned stub: the guard now runs the real BrowserQA
	// against the scripted scaffold fake (same adaptation pattern as the
	// WP-5 fake-runner row above, commit 86f4a2b).
	qa, err := New(Deps{Cfg: cfg, Queue: q, Browser: newQaFake()}, quietLog()).
		BrowserQA(ctx, domain.QAInput{RunContext: rc, BaseURL: deploy.BaseURL,
			Criteria: []domain.PlanCriterion{{ID: "c1", Text: "hero renders", Mandatory: true}}})
	if err != nil {
		t.Fatalf("WP-6 BrowserQA: %v", err)
	}
	if err := qa.Validate(); err != nil || !qa.Verdict.Pass {
		t.Errorf("WP-6 BrowserQA output invalid: %v (pass=%v)", err, qa.Verdict.Pass)
	}

	id, err := f.RequestApproval(ctx, domain.ApprovalRequest{RunID: "run-9", TaskID: "t9", BaseURL: deploy.BaseURL})
	if err != nil || id == "" {
		t.Fatalf("WP-7 RequestApproval stub: id=%q err=%v", id, err)
	}
	items, err := q.List(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("approval queue wiring: items=%d err=%v", len(items), err)
	}
}
