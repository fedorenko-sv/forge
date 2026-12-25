package domain

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Task is a work request accepted by the API and fed into a pipeline run.
type Task struct {
	ID        string            `json:"id"`
	Brief     string            `json:"brief"` // free-form work description
	Kind      string            `json:"kind"`  // task class, e.g. "landing"
	Labels    map[string]string `json:"labels,omitempty"`
	CreatedAt time.Time         `json:"created_at"`
}

// Validate implements Validator.
func (t Task) Validate() error {
	if t.ID == "" {
		return errors.New("task: id is required")
	}
	if t.Brief == "" {
		return errors.New("task: brief is required")
	}
	return nil
}

// TaskStatus is the lifecycle status of a pipeline run.
type TaskStatus string

const (
	StatusReceived         TaskStatus = "received"
	StatusRunning          TaskStatus = "running"
	StatusAwaitingApproval TaskStatus = "awaiting_approval"
	StatusApproved         TaskStatus = "approved"
	StatusRejected         TaskStatus = "rejected"
	StatusDone             TaskStatus = "done"
	StatusFailedQA         TaskStatus = "failed_qa"           // QA failed after regen budget
	StatusFailedExhausted  TaskStatus = "failed_reject_limit" // human rejects exhausted
	StatusFailed           TaskStatus = "failed"              // stage error escalated
)

// StageStatus is the status of a single stage run record.
type StageStatus string

const (
	StageSucceeded StageStatus = "succeeded"
	StageFailed    StageStatus = "failed"
)

// Stage names as registered with Temporal (activity names).
const (
	StageScore           = "Score"
	StagePlan            = "Plan"
	StageSpec            = "Spec"
	StageCodegen         = "Codegen"
	StageDeploy          = "Deploy"
	StageBrowserQA       = "BrowserQA"
	StageRequestApproval = "RequestApproval"
)

// AllStages lists stage names in canonical happy-path order.
var AllStages = []string{
	StageScore, StagePlan, StageSpec, StageCodegen, StageDeploy,
	StageBrowserQA, StageRequestApproval,
}

// FileRef references a binary artifact in the run workspace on disk.
// RelPath is relative to the workspace root of the run
// (<WORKSPACE_ROOT>/<run_id>/...). Bytes never go through Temporal payloads.
type FileRef struct {
	RelPath  string `json:"rel_path"`
	Kind     string `json:"kind"` // "screenshot" | "artifact-dir" | "file" | "log" | "report"
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	MimeType string `json:"mime_type,omitempty"`
}

// Validate implements Validator.
func (f FileRef) Validate() error {
	if f.RelPath == "" {
		return errors.New("file_ref: rel_path is required")
	}
	if f.Kind == "" {
		return errors.New("file_ref: kind is required")
	}
	return nil
}

// RunContext identifies the pipeline run for activity inputs. RunID equals the
// Temporal Workflow ID; it must be taken from workflow.GetInfo, never generated.
type RunContext struct {
	RunID  string `json:"run_id"`
	TaskID string `json:"task_id"`
}

// Cost is the resource spend of one stage or of a whole run. Estimated=true
// means the provider did not return usage and the numbers are heuristic.
type Cost struct {
	TokensIn  int64   `json:"tokens_in"`
	TokensOut int64   `json:"tokens_out"`
	Rubles    float64 `json:"rubles"`
	Estimated bool    `json:"estimated"`
}

// Add sums costs; the result is Estimated if either side is estimated.
func (c Cost) Add(o Cost) Cost {
	return Cost{
		TokensIn:  c.TokensIn + o.TokensIn,
		TokensOut: c.TokensOut + o.TokensOut,
		Rubles:    c.Rubles + o.Rubles,
		Estimated: c.Estimated || o.Estimated,
	}
}

// ---- Workflow-level contract -------------------------------------------------

// WorkflowInput is the payload of the ForgePipeline workflow.
type WorkflowInput struct {
	Task Task `json:"task"`
	// MaxAutoRegens bounds automatic codegen regeneration after a QA fail
	// within one round (design: bounded counter per run).
	MaxAutoRegens int `json:"max_auto_regens"`
	// MaxRejects bounds human reject rounds (spec->codegen->QA re-entry).
	MaxRejects int `json:"max_rejects"`
}

// Validate implements Validator.
func (w WorkflowInput) Validate() error {
	if err := w.Task.Validate(); err != nil {
		return err
	}
	if w.MaxAutoRegens < 0 || w.MaxRejects < 0 {
		return errors.New("workflow_input: negative loop bounds")
	}
	return nil
}

// StageRun is one record of stage execution (registry row / outcome summary).
type StageRun struct {
	RunID     string      `json:"run_id"`
	Stage     string      `json:"stage"`
	Attempt   int         `json:"attempt"` // Temporal activity attempt (1-based)
	Status    StageStatus `json:"status"`
	Cost      Cost        `json:"cost"`
	Error     string      `json:"error,omitempty"`
	StartedAt time.Time   `json:"started_at"`
	EndedAt   time.Time   `json:"ended_at"`
}

// RunOutcome is the workflow result: full per-stage summary plus decision.
type RunOutcome struct {
	RunID         string            `json:"run_id"`
	Status        TaskStatus        `json:"status"`
	Stages        []StageRun        `json:"stages"`
	Cost          Cost              `json:"cost"`
	BaseURL       string            `json:"base_url,omitempty"` // deployed artifact URL
	Decision      *ApprovalDecision `json:"decision,omitempty"`
	AutoRegens    int               `json:"auto_regens_used"`
	RejectRounds  int               `json:"reject_rounds"`
	SpecFeedbacks []string          `json:"spec_feedbacks,omitempty"`
}

// ---- Stage contracts ---------------------------------------------------------

// ScoreInput / ScoreResult: triage scoring of an incoming task.
type ScoreInput struct {
	Task Task `json:"task"`
}

type ScoreResult struct {
	Score     float64  `json:"score"` // 0..1
	RedFlags  []string `json:"red_flags,omitempty"`
	Rationale string   `json:"rationale"`
	Cost      Cost     `json:"cost"`
}

// Validate implements Validator.
func (s ScoreResult) Validate() error {
	if s.Score < 0 || s.Score > 1 {
		return fmt.Errorf("score_result: score %v out of range [0,1]", s.Score)
	}
	if s.Rationale == "" {
		return errors.New("score_result: rationale is required")
	}
	return nil
}

// PlanInput / PlanResult: work plan with acceptance criteria.
type PlanInput struct {
	RunContext
	Task  Task        `json:"task"`
	Score ScoreResult `json:"score"`
}

type PlanCriterion struct {
	ID        string `json:"id"`
	Text      string `json:"text"`
	Mandatory bool   `json:"mandatory"`
}

type PlanStage struct {
	Name string `json:"name"`
	Goal string `json:"goal"`
}

type PlanResult struct {
	Stages      []PlanStage     `json:"stages"`
	Criteria    []PlanCriterion `json:"criteria"`
	Assumptions []string        `json:"assumptions,omitempty"`
	Cost        Cost            `json:"cost"`
}

// Validate implements Validator.
func (p PlanResult) Validate() error {
	if len(p.Stages) == 0 {
		return errors.New("plan_result: at least one stage is required")
	}
	if len(p.Criteria) == 0 {
		return errors.New("plan_result: at least one acceptance criterion is required")
	}
	seen := map[string]bool{}
	for _, c := range p.Criteria {
		if c.ID == "" || c.Text == "" {
			return errors.New("plan_result: criterion must have id and text")
		}
		if seen[c.ID] {
			return fmt.Errorf("plan_result: duplicate criterion id %q", c.ID)
		}
		seen[c.ID] = true
	}
	return nil
}

// SpecInput / SpecResult: specification ("TZ") for the artifact builder.
// Feedback carries human reject text on re-entry rounds ("" on first round).
type SpecInput struct {
	RunContext
	Task     Task       `json:"task"`
	Plan     PlanResult `json:"plan"`
	Feedback string     `json:"feedback,omitempty"`
}

type SpecSection struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type SpecResult struct {
	Summary         string        `json:"summary"`
	Sections        []SpecSection `json:"sections"`
	FeedbackApplied string        `json:"feedback_applied,omitempty"`
	Cost            Cost          `json:"cost"`
}

// Validate implements Validator.
func (s SpecResult) Validate() error {
	if s.Summary == "" {
		return errors.New("spec_result: summary is required")
	}
	for _, sec := range s.Sections {
		if sec.Title == "" {
			return errors.New("spec_result: every section must have a title")
		}
	}
	return nil
}

// CodegenInput / CodegenResult: CLI coding agent run against the scaffold.
type CodegenInput struct {
	RunContext
	Plan     PlanResult `json:"plan"`
	Spec     SpecResult `json:"spec"`
	Feedback string     `json:"feedback,omitempty"`
}

type CodegenResult struct {
	Artifact FileRef  `json:"artifact"` // kind "artifact-dir": static HTML/CSS/JS bundle
	Entry    FileRef  `json:"entry"`    // kind "file": index.html inside the artifact
	LogRef   *FileRef `json:"log_ref,omitempty"`
	Cost     Cost     `json:"cost"`
}

// Validate implements Validator.
func (c CodegenResult) Validate() error {
	if err := c.Artifact.Validate(); err != nil {
		return fmt.Errorf("codegen_result.artifact: %w", err)
	}
	if err := c.Entry.Validate(); err != nil {
		return fmt.Errorf("codegen_result.entry: %w", err)
	}
	return nil
}

// DeployInput / DeployResult: serve the static artifact in the sandbox network.
type DeployInput struct {
	RunContext
	Artifact FileRef `json:"artifact"`
	Entry    FileRef `json:"entry"`
}

type DeployResult struct {
	BaseURL string `json:"base_url"` // http://host:port/<run_id>/
	RootDir string `json:"root_dir"` // absolute dir being served (workspace path)
}

// Validate implements Validator.
func (d DeployResult) Validate() error {
	if d.BaseURL == "" {
		return errors.New("deploy_result: base_url is required")
	}
	return nil
}

// QAInput / QAReport: browser QA against acceptance criteria + LLM judge verdict.
type QAInput struct {
	RunContext
	BaseURL  string          `json:"base_url"`
	Criteria []PlanCriterion `json:"criteria"`
}

type QACheck struct {
	CriterionID string   `json:"criterion_id"`
	Pass        bool     `json:"pass"`
	Evidence    *FileRef `json:"evidence,omitempty"`
	Note        string   `json:"note,omitempty"`
}

type QAVerdict struct {
	Pass    bool      `json:"pass"`
	Summary string    `json:"summary"`
	Checks  []QACheck `json:"checks"`
	Cost    Cost      `json:"cost"`
}

// Validate implements Validator.
func (v QAVerdict) Validate() error {
	if len(v.Checks) == 0 {
		return errors.New("qa_verdict: at least one check is required")
	}
	if v.Summary == "" {
		return errors.New("qa_verdict: summary is required")
	}
	return nil
}

// FeedbackText renders failing checks as regeneration feedback for spec stage.
func (v QAVerdict) FeedbackText() string {
	var parts []string
	for _, c := range v.Checks {
		if !c.Pass {
			parts = append(parts, fmt.Sprintf("%s: %s", c.CriterionID, c.Note))
		}
	}
	if len(parts) == 0 {
		return v.Summary
	}
	sort.Strings(parts)
	return "QA failed: " + strings.Join(parts, "; ")
}

// QAReport bundles the verdict with run-workspace artifacts (screenshots).
type QAReport struct {
	Verdict       QAVerdict `json:"verdict"`
	Screenshots   []FileRef `json:"screenshots,omitempty"`
	ConsoleErrors []string  `json:"console_errors,omitempty"`
}

// Validate implements Validator.
func (q QAReport) Validate() error {
	return q.Verdict.Validate()
}

// Approval contracts.
type ApprovalRequest struct {
	RunID     string   `json:"run_id"`
	TaskID    string   `json:"task_id"`
	BaseURL   string   `json:"base_url"`
	Summary   string   `json:"summary"`
	ReportRef *FileRef `json:"report_ref,omitempty"`

	// WP-10 (integration glue, architect-sanctioned): data for the human
	// approval card. All optional — zero values keep the legacy card, and
	// old pending_approvals rows read back with them empty.
	Brief          string  `json:"brief,omitempty"`           // task brief, source of title + excerpt
	ScreenshotPath string  `json:"screenshot_path,omitempty"` // first QA screenshot, FileRef.RelPath (relative to <WORKSPACE_ROOT>/<run_id>/)
	QAPassed       int     `json:"qa_passed,omitempty"`       // passed QA checks
	QATotal        int     `json:"qa_total,omitempty"`        // total QA checks
	CostRubles     float64 `json:"cost_rubles,omitempty"`     // run cost so far
	Attempts       int     `json:"attempts,omitempty"`        // stage executions so far (regens included)
}

// ApprovalDecision is the payload of the "approval.decided" signal.
type ApprovalDecision struct {
	Approved  bool      `json:"approved"`
	Feedback  string    `json:"feedback,omitempty"`
	DecidedBy string    `json:"decided_by"`
	DecidedAt time.Time `json:"decided_at"`
}

// Validate implements Validator.
func (d ApprovalDecision) Validate() error {
	if d.DecidedBy == "" {
		return errors.New("approval_decision: decided_by is required")
	}
	if !d.Approved && d.Feedback == "" {
		return errors.New("approval_decision: reject requires feedback")
	}
	return nil
}
