package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	wfapi "go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
	"github.com/fedorenko-sv/forge/internal/registry"
)

// temporalAPI is the narrow slice of client.Client the gateway uses —
// production passes the real (lazy) client, tests pass a fake.
type temporalAPI interface {
	ExecuteWorkflow(ctx context.Context, options client.StartWorkflowOptions,
		workflow interface{}, args ...interface{}) (client.WorkflowRun, error)
	DescribeWorkflowExecution(ctx context.Context, workflowID, runID string) (
		*wfapi.DescribeWorkflowExecutionResponse, error)
}

var errIDGeneration = errors.New("task id generation failed")

// store is the registry surface the gateway needs: the frozen Registry
// contract plus the WP-1 read/compensation helpers that live on the
// concrete PostgresRegistry (interface itself is frozen).
type store interface {
	registry.Registry
	ListTasks(ctx context.Context) ([]registry.TaskRow, error)
	GetRun(ctx context.Context, runID string) (registry.RunDetail, bool, error)
	DeleteTask(ctx context.Context, id string) error
}

type server struct {
	store     store
	wf        temporalAPI
	taskQueue string
	log       *slog.Logger
}

func (s *server) routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("POST /api/tasks", s.handleCreateTask)
	mux.HandleFunc("GET /api/tasks", s.handleListTasks)
	mux.HandleFunc("GET /api/runs/{run_id}", s.handleGetRun)
}

func (s *server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "forge-api"})
}

type createTaskRequest struct {
	Brief  string            `json:"brief"`
	Kind   string            `json:"kind"`
	Labels map[string]string `json:"labels,omitempty"`
}

// handleCreateTask is the WP-1 intake path: registry.PutTask, then start the
// ForgePipeline workflow with the deterministic id
// orchestrator.WorkflowIDPrefix+"-"+taskID and REJECT_DUPLICATE reuse policy.
// Any start failure cancels the intake row (DeleteTask) and answers 502.
func (s *server) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var req createTaskRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	if req.Brief == "" {
		writeError(w, http.StatusBadRequest, "brief is required")
		return
	}
	taskID, err := newTaskID()
	if err != nil {
		writeError(w, http.StatusInternalServerError, errIDGeneration.Error())
		return
	}
	task := domain.Task{
		ID: taskID, Brief: req.Brief, Kind: req.Kind,
		Labels: req.Labels, CreatedAt: time.Now().UTC(),
	}
	if err := task.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	runID := registry.RunIDForTaskID(taskID)

	if err := s.store.PutTask(r.Context(), task); err != nil {
		s.log.Error("registry PutTask", "task_id", taskID, "err", err)
		writeError(w, http.StatusBadGateway, "registry write failed")
		return
	}

	// Loop bounds: design defaults 2/2 via the frozen workflow constants.
	in := domain.WorkflowInput{
		Task:          task,
		MaxAutoRegens: orchestrator.DefaultMaxAutoRegens,
		MaxRejects:    orchestrator.DefaultMaxRejects,
	}
	run, err := s.wf.ExecuteWorkflow(r.Context(), client.StartWorkflowOptions{
		ID:                    runID,
		TaskQueue:             s.taskQueue,
		WorkflowIDReusePolicy: enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
	}, orchestrator.ForgePipeline, in)
	if err != nil {
		// Compensating write: the intake row must not outlive a failed start.
		if delErr := s.store.DeleteTask(r.Context(), taskID); delErr != nil {
			s.log.Error("rollback DeleteTask after failed start",
				"task_id", taskID, "start_err", err, "del_err", delErr)
		}
		s.log.Error("StartWorkflow", "run_id", runID, "err", err)
		writeError(w, http.StatusBadGateway, "workflow start failed: "+err.Error())
		return
	}

	s.log.Info("task accepted", "task_id", taskID, "run_id", runID,
		"workflow_run_id", run.GetRunID())
	writeJSON(w, http.StatusOK, map[string]string{
		"task_id":         taskID,
		"run_id":          runID,
		"workflow_run_id": run.GetRunID(),
		"status":          string(domain.StatusReceived),
	})
}

func (s *server) handleListTasks(w http.ResponseWriter, r *http.Request) {
	rows, err := s.store.ListTasks(r.Context())
	if err != nil {
		s.log.Error("ListTasks", "err", err)
		writeError(w, http.StatusBadGateway, "registry read failed")
		return
	}
	if rows == nil {
		rows = []registry.TaskRow{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": rows, "count": len(rows)})
}

// temporalView is the Temporal side of GET /api/runs/{run_id}.
type temporalView struct {
	Status        string `json:"status"`
	WorkflowType  string `json:"workflow_type"`
	StartTime     string `json:"start_time,omitempty"`
	CloseTime     string `json:"close_time,omitempty"`
	HistoryLength int64  `json:"history_length"`
}

// handleGetRun merges the two views. Temporal is the truth: divergence
// against the registry projection is displayed, never repaired (PLAN WP-1).
func (s *server) handleGetRun(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("run_id")
	if runID == "" {
		writeError(w, http.StatusBadRequest, "run_id is required")
		return
	}

	resp := map[string]any{"run_id": runID}
	tv, terr := s.describeRun(r.Context(), runID)
	switch {
	case terr == nil:
		resp["temporal"] = tv
	case errors.Is(terr, errRunNotFound):
		resp["temporal"] = nil
		resp["temporal_error"] = "workflow execution not found"
	default:
		resp["temporal"] = nil
		resp["temporal_error"] = terr.Error()
	}

	detail, found, rerr := s.store.GetRun(r.Context(), runID)
	if rerr != nil {
		s.log.Error("registry GetRun", "run_id", runID, "err", rerr)
		writeError(w, http.StatusBadGateway, "registry read failed")
		return
	}
	if found {
		resp["registry"] = detail
	}
	if terr != nil && !found {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"run_id": runID, "error": "unknown run (not in Temporal, not in registry)",
		})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

var errRunNotFound = errors.New("workflow execution not found")

func (s *server) describeRun(ctx context.Context, runID string) (*temporalView, error) {
	desc, err := s.wf.DescribeWorkflowExecution(ctx, runID, "")
	if err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return nil, errRunNotFound
		}
		return nil, fmt.Errorf("temporal describe: %w", err)
	}
	info := desc.GetWorkflowExecutionInfo()
	v := &temporalView{
		Status:        info.GetStatus().String(),
		WorkflowType:  info.GetType().GetName(),
		HistoryLength: info.GetHistoryLength(),
	}
	if st := info.GetStartTime(); st != nil {
		v.StartTime = st.AsTime().UTC().Format(time.RFC3339)
	}
	if ct := info.GetCloseTime(); ct != nil {
		v.CloseTime = ct.AsTime().UTC().Format(time.RFC3339)
	}
	return v, nil
}

// ---- in-memory store (dev mode without DATABASE_URL, unit tests) -------------

// memStore satisfies store without Postgres. It embeds the frozen
// registry.Mem for the shared contract behaviour and layers the read side
// (task list with status, run detail, intake rollback) on top.
type memStore struct {
	mu sync.RWMutex
	*registry.Mem
	order   []string
	tasks   map[string]*registry.TaskRow
	runs    map[string]*registry.RunDetail
	deleted map[string]bool // deleted task ids (Mem has no delete)
}

func newMemStore() *memStore {
	return &memStore{
		Mem:     registry.NewMem(),
		tasks:   map[string]*registry.TaskRow{},
		runs:    map[string]*registry.RunDetail{},
		deleted: map[string]bool{},
	}
}

func (m *memStore) runDetail(runID string) *registry.RunDetail {
	d, ok := m.runs[runID]
	if !ok {
		d = &registry.RunDetail{TaskID: registry.TaskIDFromRunID(runID)}
		m.runs[runID] = d
	}
	return d
}

func (m *memStore) PutTask(ctx context.Context, t domain.Task) error {
	if err := t.Validate(); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.tasks[t.ID]; !ok {
		m.order = append(m.order, t.ID)
	}
	status := string(domain.StatusReceived)
	if row, ok := m.tasks[t.ID]; ok {
		status = row.Status // re-put must not reset lifecycle progress
	} else {
		m.tasks[t.ID] = &registry.TaskRow{Task: t, Status: status,
			RunID: registry.RunIDForTaskID(t.ID)}
	}
	m.tasks[t.ID].Task = t
	m.tasks[t.ID].Status = status
	return m.Mem.PutTask(ctx, t)
}

func (m *memStore) GetTask(ctx context.Context, id string) (domain.Task, bool, error) {
	m.mu.RLock()
	gone := m.deleted[id]
	m.mu.RUnlock()
	if gone {
		return domain.Task{}, false, nil
	}
	return m.Mem.GetTask(ctx, id)
}

func (m *memStore) PutStageRun(ctx context.Context, sr domain.StageRun) error {
	m.mu.Lock()
	m.runDetail(sr.RunID).Stages = append(m.runDetail(sr.RunID).Stages, sr)
	m.mu.Unlock()
	return m.Mem.PutStageRun(ctx, sr)
}

func (m *memStore) PutDecision(ctx context.Context, runID string, d domain.ApprovalDecision) error {
	dd := d
	m.mu.Lock()
	m.runDetail(runID).Decision = &dd
	m.mu.Unlock()
	return m.Mem.PutDecision(ctx, runID, d)
}

func (m *memStore) PutRunOutcome(ctx context.Context, o domain.RunOutcome) error {
	m.mu.Lock()
	m.runDetail(o.RunID).Outcome = &o
	m.runDetail(o.RunID).Status = string(o.Status)
	if tid := registry.TaskIDFromRunID(o.RunID); tid != "" {
		if row, ok := m.tasks[tid]; ok {
			row.Status = string(o.Status)
		}
	}
	m.mu.Unlock()
	return m.Mem.PutRunOutcome(ctx, o)
}

func (m *memStore) ListPendingApprovals(ctx context.Context) ([]domain.ApprovalRequest, error) {
	return m.Mem.ListPendingApprovals(ctx)
}

func (m *memStore) ListTasks(_ context.Context) ([]registry.TaskRow, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]registry.TaskRow, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- { // newest first
		out = append(out, *m.tasks[m.order[i]])
	}
	return out, nil
}

func (m *memStore) GetRun(_ context.Context, runID string) (registry.RunDetail, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	d, ok := m.runs[runID]
	if !ok {
		return registry.RunDetail{}, false, nil
	}
	return *d, true, nil
}

func (m *memStore) DeleteTask(_ context.Context, id string) error {
	m.mu.Lock()
	for i, tid := range m.order {
		if tid == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
	delete(m.tasks, id)
	m.deleted[id] = true
	m.mu.Unlock()
	return nil
}
