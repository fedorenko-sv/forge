package domain

import (
	"encoding/json"
	"testing"
)

// sampleContracts returns one representative (populated) value of every type
// that crosses a Temporal activity boundary.
func sampleContracts(t *testing.T) map[string]any {
	t.Helper()
	ref := func(name, kind string) FileRef {
		return FileRef{
			RelPath:  "runs/demo/" + name,
			Kind:     kind,
			SHA256:   "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
			Size:     1024,
			MimeType: "application/octet-stream",
		}
	}
	crit := []PlanCriterion{{ID: "c1", Text: "Contact form submits and shows a thank-you message", Mandatory: true}}
	plan := PlanResult{
		Stages:      []PlanStage{{Name: "hero", Goal: "Hero section with cafe name and hours"}},
		Criteria:    crit,
		Assumptions: []string{"Single-page landing, Russian copy"},
	}
	spec := SpecResult{
		Summary:  "One-page landing for cafe Par",
		Sections: []SpecSection{{Title: "Hero", Body: "Name, tagline, hours, address"}},
	}
	return map[string]any{
		"WorkflowInput": WorkflowInput{Task: Task{ID: "t1", Brief: "landing for cafe Par", Kind: "landing"}, MaxAutoRegens: 2, MaxRejects: 2},
		"ScoreInput":    ScoreInput{Task: Task{ID: "t1", Brief: "landing for cafe Par"}},
		"ScoreResult":   ScoreResult{Score: 0.8, RedFlags: []string{}, Rationale: "clear scope, fair budget"},
		"PlanInput":     PlanInput{RunContext: RunContext{RunID: "r1", TaskID: "t1"}, Task: Task{ID: "t1", Brief: "b"}, Score: ScoreResult{Score: 0.8, Rationale: "r"}},
		"PlanResult":    plan,
		"SpecInput":     SpecInput{RunContext: RunContext{RunID: "r1", TaskID: "t1"}, Task: Task{ID: "t1", Brief: "b"}, Plan: plan, Feedback: "make the form lighter"},
		"SpecResult":    spec,
		"CodegenInput":  CodegenInput{RunContext: RunContext{RunID: "r1", TaskID: "t1"}, Plan: plan, Spec: spec},
		"CodegenResult": CodegenResult{Artifact: ref("artifact", "artifact-dir"), Entry: ref("artifact/index.html", "file"), LogRef: ptr(ref("logs/codegen.log", "log"))},
		"DeployInput":   DeployInput{RunContext: RunContext{RunID: "r1", TaskID: "t1"}, Artifact: ref("artifact", "artifact-dir"), Entry: ref("artifact/index.html", "file")},
		"DeployResult":  DeployResult{BaseURL: "http://127.0.0.1:8095/r1/", RootDir: "C:/forge-workspace/r1/artifact"},
		"QAInput":       QAInput{RunContext: RunContext{RunID: "r1", TaskID: "t1"}, BaseURL: "http://127.0.0.1:8095/r1/", Criteria: crit},
		"QAReport": QAReport{
			Verdict: QAVerdict{
				Pass: true, Summary: "all mandatory criteria hold",
				Checks: []QACheck{{CriterionID: "c1", Pass: true, Evidence: ptr(ref("qa/c1.png", "screenshot")), Note: "form submits"}},
			},
			Screenshots:   []FileRef{ref("qa/desktop-full.png", "screenshot")},
			ConsoleErrors: nil,
		},
		"ApprovalRequest":  ApprovalRequest{RunID: "r1", TaskID: "t1", BaseURL: "http://127.0.0.1:8095/r1/", Summary: "landing ready", ReportRef: ptr(ref("report/summary.json", "report"))},
		"ApprovalDecision": ApprovalDecision{Approved: true, DecidedBy: "telegram:@user"},
		"StageRun":         StageRun{RunID: "r1", Stage: StageScore, Attempt: 1, Status: StageSucceeded},
		"RunOutcome":       RunOutcome{RunID: "r1", Status: StatusDone, Stages: []StageRun{{RunID: "r1", Stage: StageScore, Attempt: 1, Status: StageSucceeded}}, Cost: Cost{TokensIn: 100, TokensOut: 50, Rubles: 1.5}},
	}
}

func ptr[T any](v T) *T { return &v }

// Every contract must serialize to well under the hard payload budget.
// Binary data belongs on disk behind FileRef (architecture-review B1).
func TestContractsFitPayloadBudget(t *testing.T) {
	for name, v := range sampleContracts(t) {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("%s: marshal: %v", name, err)
		}
		if len(b) > PayloadBudgetSoft {
			t.Errorf("%s: size %d exceeds soft budget %d", name, len(b), PayloadBudgetSoft)
		}
	}
}

func TestValidators(t *testing.T) {
	if err := (ScoreResult{Score: 2}).Validate(); err == nil {
		t.Error("score out of range must fail")
	}
	if err := (PlanResult{}).Validate(); err == nil {
		t.Error("empty plan must fail")
	}
	if err := (PlanResult{Stages: []PlanStage{{Name: "a", Goal: "b"}}, Criteria: []PlanCriterion{{ID: "x"}, {ID: "x"}}}).Validate(); err == nil {
		t.Error("duplicate criterion ids must fail")
	}
	if err := (ApprovalDecision{Approved: false, DecidedBy: "web"}).Validate(); err == nil {
		t.Error("reject without feedback must fail")
	}
	if err := (CodegenResult{}).Validate(); err == nil {
		t.Error("empty artifact refs must fail")
	}
}
