// Package registry is the Postgres projection of pipeline state for queries
// (dashboards, approval list). Truth stays in Temporal history; the registry is
// rebuildable. WRITE PATH: activities/interceptors only. The workflow must
// never read from or write to the registry (determinism, R1/R4).
//
// WP-1 implements PostgresRegistry (pgx) with idempotent upserts keyed by
// (run_id, stage, attempt) — activity replay re-writes the same rows (R4).
// Contract changes here need architect sign-off.
package registry

import (
	"context"
	"sort"
	"sync"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// Registry is the storage contract used by activities, api and web UI.
type Registry interface {
	PutTask(ctx context.Context, t domain.Task) error
	GetTask(ctx context.Context, id string) (domain.Task, bool, error)

	// PutStageRun upserts by (RunID, Stage, Attempt, StartedAt).
	PutStageRun(ctx context.Context, r domain.StageRun) error

	PutDecision(ctx context.Context, runID string, d domain.ApprovalDecision) error

	// PutRunOutcome stores the terminal RunOutcome of a run.
	PutRunOutcome(ctx context.Context, o domain.RunOutcome) error

	// ListPendingApprovals returns runs in awaiting_approval state, oldest first.
	ListPendingApprovals(ctx context.Context) ([]domain.ApprovalRequest, error)
}

// Mem is an in-process Registry for tests and single-process dev mode.
// WP-1: PostgresRegistry in postgres.go, same interface.
type Mem struct {
	mu        sync.RWMutex
	tasks     map[string]domain.Task
	runs      map[string][]domain.StageRun
	decisions map[string]domain.ApprovalDecision
	outcomes  map[string]domain.RunOutcome
	pending   map[string]domain.ApprovalRequest
}

// NewMem builds an empty in-memory registry.
func NewMem() *Mem {
	return &Mem{
		tasks:     map[string]domain.Task{},
		runs:      map[string][]domain.StageRun{},
		decisions: map[string]domain.ApprovalDecision{},
		outcomes:  map[string]domain.RunOutcome{},
		pending:   map[string]domain.ApprovalRequest{},
	}
}

// PutTask implements Registry.
func (m *Mem) PutTask(_ context.Context, t domain.Task) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tasks[t.ID] = t
	return nil
}

// GetTask implements Registry.
func (m *Mem) GetTask(_ context.Context, id string) (domain.Task, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	t, ok := m.tasks[id]
	return t, ok, nil
}

// PutStageRun implements Registry (append-only in Mem; SQL does true upsert).
func (m *Mem) PutStageRun(_ context.Context, r domain.StageRun) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs[r.RunID] = append(m.runs[r.RunID], r)
	return nil
}

// PutDecision implements Registry.
func (m *Mem) PutDecision(_ context.Context, runID string, d domain.ApprovalDecision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.decisions[runID] = d
	delete(m.pending, runID)
	return nil
}

// PutRunOutcome implements Registry.
func (m *Mem) PutRunOutcome(_ context.Context, o domain.RunOutcome) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outcomes[o.RunID] = o
	return nil
}

// ListPendingApprovals implements Registry.
func (m *Mem) ListPendingApprovals(_ context.Context) ([]domain.ApprovalRequest, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]domain.ApprovalRequest, 0, len(m.pending))
	for _, r := range m.pending {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RunID < out[j].RunID })
	return out, nil
}

// EnqueuePending records a run as awaiting approval (called by the approval
// queue implementation, WP-7 wires queue→registry).
func (m *Mem) EnqueuePending(_ context.Context, r domain.ApprovalRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pending[r.RunID] = r
	return nil
}
