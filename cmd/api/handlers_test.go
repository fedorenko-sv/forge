package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	wfdef "go.temporal.io/api/workflow/v1"
	wfapi "go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
	"github.com/fedorenko-sv/forge/internal/registry"
)

// ---- fakes -------------------------------------------------------------------

// fakeRun embeds the interface for method-set completeness; only the getters
// the handler uses are implemented.
type fakeRun struct {
	client.WorkflowRun
	id    string
	runID string
}

func (f *fakeRun) GetID() string    { return f.id }
func (f *fakeRun) GetRunID() string { return f.runID }

type startCall struct {
	options  client.StartWorkflowOptions
	workflow any
	args     []any
}

type fakeTemporal struct {
	startErr error
	starts   []startCall

	descResp  *wfapi.DescribeWorkflowExecutionResponse
	descErr   error
	describes []string
}

func (f *fakeTemporal) ExecuteWorkflow(_ context.Context, options client.StartWorkflowOptions,
	workflow any, args ...any) (client.WorkflowRun, error) {
	f.starts = append(f.starts, startCall{options: options, workflow: workflow, args: args})
	if f.startErr != nil {
		return nil, f.startErr
	}
	return &fakeRun{id: options.ID, runID: "wf-run-1"}, nil
}

func (f *fakeTemporal) DescribeWorkflowExecution(_ context.Context, workflowID, _ string) (
	*wfapi.DescribeWorkflowExecutionResponse, error) {
	f.describes = append(f.describes, workflowID)
	if f.descErr != nil {
		return nil, f.descErr
	}
	return f.descResp, nil
}

func newTestServer() (*server, *memStore, *fakeTemporal) {
	st := newMemStore()
	ft := &fakeTemporal{}
	s := &server{store: st, wf: ft, taskQueue: "forge",
		log: slog.New(slog.NewTextHandler(discard{}, nil))}
	return s, st, ft
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }

func do(s *server, method, target, body string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	s.routes(mux)
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, target, nil)
	} else {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// ---- tests -------------------------------------------------------------------

func TestHealthz(t *testing.T) {
	s, _, _ := newTestServer()
	rec := do(s, "GET", "/healthz", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
}

func TestCreateTaskStartsWorkflow(t *testing.T) {
	s, st, ft := newTestServer()
	rec := do(s, "POST", "/api/tasks", `{"brief":"landing for cafe Par","kind":"landing"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d body = %s", rec.Code, rec.Body.String())
	}
	var resp map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	taskID := resp["task_id"]
	if taskID == "" || resp["run_id"] != registry.RunIDForTaskID(taskID) {
		t.Fatalf("response mismatch: %v", resp)
	}
	if resp["status"] != string(domain.StatusReceived) {
		t.Errorf("status = %q", resp["status"])
	}

	// Registry got the intake row.
	got, found, err := st.GetTask(context.Background(), taskID)
	if err != nil || !found {
		t.Fatalf("task not stored: found=%v err=%v", found, err)
	}
	if got.Brief != "landing for cafe Par" || got.Kind != "landing" {
		t.Errorf("stored task mismatch: %+v", got)
	}

	// Exactly one workflow start with the WP-1 contract: id, policy, args.
	if len(ft.starts) != 1 {
		t.Fatalf("starts = %d, want 1", len(ft.starts))
	}
	call := ft.starts[0]
	if call.options.ID != "forge-run-"+taskID {
		t.Errorf("workflow id = %q", call.options.ID)
	}
	if call.options.WorkflowIDReusePolicy != enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE {
		t.Errorf("reuse policy = %v", call.options.WorkflowIDReusePolicy)
	}
	if call.options.TaskQueue != "forge" {
		t.Errorf("task queue = %q", call.options.TaskQueue)
	}
	in, ok := call.args[0].(domain.WorkflowInput)
	if !ok || len(call.args) != 1 {
		t.Fatalf("args = %T", call.args)
	}
	if in.MaxAutoRegens != orchestrator.DefaultMaxAutoRegens ||
		in.MaxRejects != orchestrator.DefaultMaxRejects {
		t.Errorf("loop bounds = %d/%d, want defaults %d/%d",
			in.MaxAutoRegens, in.MaxRejects,
			orchestrator.DefaultMaxAutoRegens, orchestrator.DefaultMaxRejects)
	}
	if in.Task.ID != taskID {
		t.Errorf("workflow input task = %+v", in.Task)
	}

	// Listing shows the accepted task with its run id.
	rec = do(s, "GET", "/api/tasks", "")
	var list struct {
		Tasks []registry.TaskRow `json:"tasks"`
		Count int                `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Count != 1 || list.Tasks[0].RunID != resp["run_id"] ||
		list.Tasks[0].Status != string(domain.StatusReceived) {
		t.Fatalf("list mismatch: %s", rec.Body.String())
	}
}

func TestCreateTaskValidation(t *testing.T) {
	s, st, ft := newTestServer()
	for _, body := range []string{
		`{"kind":"landing"}`,     // missing brief
		`{"brief":""}`,           // empty brief
		`{"brief":"x","nope":1}`, // unknown field
		`not-json`,               // malformed
	} {
		rec := do(s, "POST", "/api/tasks", body)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("body %q: code = %d, want 400", body, rec.Code)
		}
	}
	if len(ft.starts) != 0 {
		t.Error("invalid requests must not start workflows")
	}
	rows, _ := st.ListTasks(context.Background())
	if len(rows) != 0 {
		t.Errorf("invalid requests must not store tasks, got %d", len(rows))
	}
}

func TestCreateTaskStartFailureRollsBackIntake(t *testing.T) {
	s, st, ft := newTestServer()
	ft.startErr = errors.New("connection refused")
	rec := do(s, "POST", "/api/tasks", `{"brief":"x","kind":"landing"}`)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("code = %d, want 502", rec.Code)
	}
	var resp map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["task_id"] != "" {
		t.Error("failed intake must not return a task_id")
	}
	// The store must be empty again (compensating DeleteTask).
	rows, _ := st.ListTasks(context.Background())
	if len(rows) != 0 {
		t.Fatalf("intake not rolled back: %+v", rows)
	}
	if _, found, _ := st.GetTask(context.Background(), "any"); found {
		t.Fatal("unexpected stored task")
	}
}

func TestGetRunTemporalOnly(t *testing.T) {
	s, _, ft := newTestServer()
	ft.descResp = &wfapi.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: &wfdef.WorkflowExecutionInfo{
			Status:        enums.WORKFLOW_EXECUTION_STATUS_RUNNING,
			Type:          &commonpb.WorkflowType{Name: "ForgePipeline"},
			StartTime:     timestamppb.Now(),
			HistoryLength: 7,
		},
	}
	rec := do(s, "GET", "/api/runs/forge-run-abc", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	tv, ok := resp["temporal"].(map[string]any)
	if !ok || tv["status"] != enums.WORKFLOW_EXECUTION_STATUS_RUNNING.String() || tv["workflow_type"] != "ForgePipeline" {
		t.Fatalf("temporal view wrong: %s", rec.Body.String())
	}
	if _, has := resp["registry"]; has {
		t.Errorf("registry view must be absent when empty: %s", rec.Body.String())
	}
}

func TestGetRunMergesRegistryAndShowsDivergence(t *testing.T) {
	s, st, ft := newTestServer()
	// Temporal says RUNNING; registry still shows the accepted status —
	// the handler must show both, not reconcile them (PLAN WP-1).
	ft.descResp = &wfapi.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: &wfdef.WorkflowExecutionInfo{
			Status: enums.WORKFLOW_EXECUTION_STATUS_RUNNING,
		},
	}
	task := domain.Task{ID: "abc", Brief: "b", CreatedAt: time.Now().UTC()}
	ctx := context.Background()
	if err := st.PutTask(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := st.PutRunOutcome(ctx, domain.RunOutcome{
		RunID: "forge-run-abc", Status: domain.StatusDone,
	}); err != nil {
		t.Fatal(err)
	}
	rec := do(s, "GET", "/api/runs/forge-run-abc", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	tv := resp["temporal"].(map[string]any)
	rv := resp["registry"].(map[string]any)
	if tv["status"] != enums.WORKFLOW_EXECUTION_STATUS_RUNNING.String() {
		t.Errorf("temporal = %v", tv["status"])
	}
	if rv["status"] != string(domain.StatusDone) {
		t.Errorf("registry = %v", rv["status"])
	}
}

func TestGetRunUnknownIs404(t *testing.T) {
	s, _, ft := newTestServer()
	ft.descErr = &serviceerror.NotFound{}
	rec := do(s, "GET", "/api/runs/forge-run-missing", "")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("code = %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestGetRunTemporalDownButKnownToRegistry(t *testing.T) {
	s, st, ft := newTestServer()
	ft.descErr = errors.New("connection refused")
	ctx := context.Background()
	if err := st.PutStageRun(ctx, domain.StageRun{
		RunID: "forge-run-xyz", Stage: domain.StageScore, Attempt: 1,
		Status: domain.StageSucceeded, StartedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	rec := do(s, "GET", "/api/runs/forge-run-xyz", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200 with registry-only view", rec.Code)
	}
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp["temporal"] != nil || resp["temporal_error"] == "" {
		t.Errorf("temporal error not surfaced: %s", rec.Body.String())
	}
	rv, ok := resp["registry"].(map[string]any)
	if !ok || rv["task_id"] != "xyz" {
		t.Errorf("registry view wrong: %v", resp["registry"])
	}
}
