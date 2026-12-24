package approval

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/registry"
)

func req(runID, taskID string) domain.ApprovalRequest {
	return domain.ApprovalRequest{RunID: runID, TaskID: taskID, BaseURL: "http://localhost:8095/" + runID + "/", Summary: "QA pass " + runID}
}

func okDecision() domain.ApprovalDecision {
	return domain.ApprovalDecision{Approved: true, DecidedBy: "test"}
}

// plainRegistry implements only the frozen interface — no EnqueuePending —
// to pin the runtime seam assertion.
type plainRegistry struct{ mem *registry.Mem }

func (p *plainRegistry) PutTask(ctx context.Context, t domain.Task) error {
	return p.mem.PutTask(ctx, t)
}
func (p *plainRegistry) GetTask(ctx context.Context, id string) (domain.Task, bool, error) {
	return p.mem.GetTask(ctx, id)
}
func (p *plainRegistry) PutStageRun(ctx context.Context, r domain.StageRun) error {
	return p.mem.PutStageRun(ctx, r)
}
func (p *plainRegistry) PutDecision(ctx context.Context, runID string, d domain.ApprovalDecision) error {
	return p.mem.PutDecision(ctx, runID, d)
}
func (p *plainRegistry) PutRunOutcome(ctx context.Context, o domain.RunOutcome) error {
	return p.mem.PutRunOutcome(ctx, o)
}
func (p *plainRegistry) ListPendingApprovals(ctx context.Context) ([]domain.ApprovalRequest, error) {
	return p.mem.ListPendingApprovals(ctx)
}

func TestRegistryQueueLifecycle(t *testing.T) {
	ctx := context.Background()
	reg := registry.NewMem()
	q := NewRegistryQueue(reg)

	id, err := q.Enqueue(ctx, req("forge-run-a", "t-a"))
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if id != "forge-run-a" {
		t.Fatalf("item id must be the run id, got %q", id)
	}
	if _, err := q.Enqueue(ctx, req("forge-run-b", "t-b")); err != nil {
		t.Fatalf("enqueue b: %v", err)
	}

	items, err := q.List(ctx)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(items) != 2 || items[0].ID != "forge-run-a" || items[1].ID != "forge-run-b" {
		t.Fatalf("unexpected list: %+v", items)
	}
	if items[0].Request.BaseURL == "" || items[0].Request.Summary == "" {
		t.Errorf("request fields must round-trip: %+v", items[0].Request)
	}

	it, found, err := q.Get(ctx, "forge-run-a")
	if err != nil || !found || it.Request.TaskID != "t-a" {
		t.Fatalf("get: found=%v err=%v item=%+v", found, err, it)
	}
	if _, found, _ := q.Get(ctx, "nope"); found {
		t.Fatal("unknown id must not be found")
	}

	// Re-enqueue of the same run is an upsert, not a duplicate (R4-style).
	if _, err := q.Enqueue(ctx, req("forge-run-a", "t-a")); err != nil {
		t.Fatalf("re-enqueue: %v", err)
	}
	if items, _ = q.List(ctx); len(items) != 2 {
		t.Fatalf("re-enqueue must upsert, list=%d", len(items))
	}

	if err := q.MarkDecided(ctx, "forge-run-a", okDecision()); err != nil {
		t.Fatalf("mark: %v", err)
	}
	items, _ = q.List(ctx)
	if len(items) != 1 || items[0].ID != "forge-run-b" {
		t.Fatalf("decided item must leave pending, list=%+v", items)
	}
	if _, found, _ := q.Get(ctx, "forge-run-a"); found {
		t.Fatal("decided item must be gone from Get")
	}
}

func TestRegistryQueueGuards(t *testing.T) {
	ctx := context.Background()
	q := NewRegistryQueue(&plainRegistry{mem: registry.NewMem()})
	if _, err := q.Enqueue(ctx, req("", "t")); err == nil {
		t.Fatal("empty RunID must fail")
	}
	if _, err := q.Enqueue(ctx, req("forge-run-x", "t")); err == nil || !strings.Contains(err.Error(), "EnqueuePending") {
		t.Fatalf("backend without EnqueuePending must fail clearly, got %v", err)
	}

	// nil registry falls back to in-process Mem (dev mode).
	if _, err := NewRegistryQueue(nil).Enqueue(ctx, req("forge-run-y", "t")); err != nil {
		t.Fatalf("nil-registry fallback: %v", err)
	}
}

func TestRegistryQueueDecideIsIdempotent(t *testing.T) {
	ctx := context.Background()
	q := NewRegistryQueue(registry.NewMem())
	if _, err := q.Enqueue(ctx, req("forge-run-r8", "t")); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	s := &mockSender{}
	svc := NewService(q, s, nil)

	st, err := svc.Decide(ctx, "forge-run-r8", okDecision())
	if err != nil || st != StatusDecided {
		t.Fatalf("first decide: st=%v err=%v", st, err)
	}
	// Second decide on the same run: the pending row is gone, so the queue
	// must refuse to re-signal (R8 first-wins on our side too).
	st, err = svc.Decide(ctx, "forge-run-r8", okDecision())
	if err != nil {
		t.Fatalf("second decide err: %v", err)
	}
	if st != StatusNotPending {
		t.Fatalf("second decide status=%v, want not-pending", st)
	}
	if s.calls() != 1 {
		t.Fatalf("signals sent: %d, want exactly 1", s.calls())
	}
}

// markFailQueue turns MarkDecided into an error: queue hygiene must never
// undo a delivered signal.
type markFailQueue struct {
	Queue
}

func (m markFailQueue) MarkDecided(context.Context, string, domain.ApprovalDecision) error {
	return errors.New("pg is on fire")
}

func TestDecideSurvivesMarkFailure(t *testing.T) {
	ctx := context.Background()
	q := NewMem()
	id, err := q.Enqueue(ctx, req("forge-run-mk", "t"))
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	s := &mockSender{}
	svc := NewService(markFailQueue{q}, s, discardLogger())

	st, err := svc.Decide(ctx, id, okDecision())
	if err != nil || st != StatusDecided {
		t.Fatalf("st=%v err=%v, want decided/nil despite mark failure", st, err)
	}
	if s.calls() != 1 {
		t.Fatalf("signals: %d", s.calls())
	}
}
