package approval

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
	"github.com/fedorenko-sv/forge/internal/registry"
)

// PendingEnqueuer is the write-side seam RegistryQueue needs on top of the
// frozen registry.Registry interface. Both registry.Mem and WP-1's
// PostgresRegistry implement it (pending_approvals table, upsert by run_id);
// the frozen interface cannot carry it, so we assert at runtime.
type PendingEnqueuer interface {
	EnqueuePending(ctx context.Context, r domain.ApprovalRequest) error
}

// ErrInvalidDecision marks caller-side validation failures (e.g. reject
// without feedback) so channels can distinguish them from signal errors.
var ErrInvalidDecision = errors.New("approval: invalid decision")

// RegistryQueue is the Queue implementation over registry.Registry: items
// live in pending_approvals, so api / webui / worker processes share one
// queue once PostgresRegistry is wired (docs/PLAN.md WP-7). Item identity is
// the run id (schema PK), which makes re-enqueue of the same run an upsert
// and double-decide detectable without extra state.
//
// The registry is a projection, not the source of truth: the workflow's
// first accepted signal wins (R8); MarkDecided only keeps the queue tidy.
type RegistryQueue struct {
	reg registry.Registry
}

// compile-time check: RegistryQueue is a Queue.
var _ Queue = (*RegistryQueue)(nil)

// NewRegistryQueue wraps reg as an approval queue. reg == nil falls back to
// an in-process registry.NewMem() (dev mode); production wiring passes the
// shared PostgresRegistry (see docs/wps/wp-7-notes.md).
func NewRegistryQueue(reg registry.Registry) *RegistryQueue {
	if reg == nil {
		reg = registry.NewMem()
	}
	return &RegistryQueue{reg: reg}
}

// Enqueue implements Queue: upserts the request into pending_approvals and
// returns the item id (== RunID).
func (q *RegistryQueue) Enqueue(ctx context.Context, req domain.ApprovalRequest) (string, error) {
	if req.RunID == "" {
		return "", errors.New("approval: Enqueue requires a non-empty RunID")
	}
	pe, ok := q.reg.(PendingEnqueuer)
	if !ok {
		return "", fmt.Errorf("approval: registry backend %T does not implement EnqueuePending", q.reg)
	}
	if err := pe.EnqueuePending(ctx, req); err != nil {
		return "", fmt.Errorf("approval: enqueue pending for run %s: %w", req.RunID, err)
	}
	return req.RunID, nil
}

// List implements Queue: pending requests, oldest first (the backend orders).
func (q *RegistryQueue) List(ctx context.Context) ([]Item, error) {
	reqs, err := q.reg.ListPendingApprovals(ctx)
	if err != nil {
		return nil, fmt.Errorf("approval: list pending: %w", err)
	}
	out := make([]Item, 0, len(reqs))
	for _, r := range reqs {
		out = append(out, Item{ID: r.RunID, Request: r})
	}
	return out, nil
}

// Get implements Queue by scanning pending approvals for the run id; a
// decided (or never existing) id is simply not found.
func (q *RegistryQueue) Get(ctx context.Context, id string) (Item, bool, error) {
	items, err := q.List(ctx)
	if err != nil {
		return Item{}, false, err
	}
	for _, it := range items {
		if it.ID == id {
			return it, true, nil
		}
	}
	return Item{}, false, nil
}

// MarkDecided implements Queue: writes the decision through the registry
// (decisions table + removal from pending_approvals by contract of
// Mem/PostgresRegistry.PutDecision).
func (q *RegistryQueue) MarkDecided(ctx context.Context, id string, d domain.ApprovalDecision) error {
	if err := q.reg.PutDecision(ctx, id, d); err != nil {
		return fmt.Errorf("approval: mark decided %s: %w", id, err)
	}
	return nil
}

// ---- decision submission ------------------------------------------------------

// Sender delivers an ApprovalDecision to the waiting workflow. It wraps
// client.SignalWorkflow so web handlers, the Telegram flow and tests share
// one pipeline with a mockable seam.
type Sender interface {
	SignalDecision(ctx context.Context, runID string, d domain.ApprovalDecision) error
}

// TemporalSender is the production Sender: SignalWorkflow(runID, "",
// orchestrator.SignalApprovalDecided, decision). The workflow drains
// duplicates, so a racing second send is harmless there (R8); Service
// prevents it from our side anyway.
type TemporalSender struct {
	c client.Client
}

// compile-time check: TemporalSender is a Sender.
var _ Sender = (*TemporalSender)(nil)

// NewTemporalSender wraps a connected Temporal client.
func NewTemporalSender(c client.Client) *TemporalSender { return &TemporalSender{c: c} }

// SignalDecision implements Sender.
func (t *TemporalSender) SignalDecision(ctx context.Context, runID string, d domain.ApprovalDecision) error {
	if t.c == nil {
		return errors.New("approval: temporal sender has no client")
	}
	if err := t.c.SignalWorkflow(ctx, runID, "", orchestrator.SignalApprovalDecided, d); err != nil {
		return fmt.Errorf("approval: signal %s for run %s: %w", orchestrator.SignalApprovalDecided, runID, err)
	}
	return nil
}

// ---- decide service -----------------------------------------------------------

// DecideStatus is the outcome of Service.Decide.
type DecideStatus int

const (
	// StatusDecided: the signal was sent and the item marked decided.
	StatusDecided DecideStatus = iota
	// StatusAlreadyDecided: the item exists but carries a decision —
	// idempotent no-op, no signal (R8 "already decided").
	StatusAlreadyDecided
	// StatusNotPending: unknown id, or the item already left the pending
	// projection (decided through another channel). Also an idempotent
	// no-op: never re-signal a run we cannot see as pending.
	StatusNotPending
)

// String renders the status for logs/pages.
func (s DecideStatus) String() string {
	switch s {
	case StatusDecided:
		return "decided"
	case StatusAlreadyDecided:
		return "already-decided"
	case StatusNotPending:
		return "not-pending"
	default:
		return "unknown"
	}
}

// Service is the channel-agnostic decide pipeline used by both the web UI
// and the Telegram bot. R8 rule lives here: a decision is sent exactly once
// per item — once the queue no longer reports it pending (or shows it
// decided), Decide is a silent no-op.
type Service struct {
	Queue  Queue
	Sender Sender
	// Now backsfills DecisionAt when the caller leaves it zero; injectable
	// for tests.
	Now func() time.Time
	Log *slog.Logger
}

// NewService builds a Service with sane defaults (UTC clock, slog.Default).
func NewService(q Queue, s Sender, log *slog.Logger) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{Queue: q, Sender: s, Now: func() time.Time { return time.Now().UTC() }, Log: log}
}

// Decide validates d (domain.ApprovalDecision.Validate), looks the item up,
// sends the workflow signal and marks the queue item decided. It returns a
// DecideStatus rather than an error for the "already gone" cases so both
// channels can render "уже решено" identically.
// Decision validation errors wrap ErrInvalidDecision (declared in telegram.go).
func (s *Service) Decide(ctx context.Context, itemID string, d domain.ApprovalDecision) (DecideStatus, error) {
	if d.DecidedAt.IsZero() && s.Now != nil {
		d.DecidedAt = s.Now()
	}
	if err := d.Validate(); err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalidDecision, err)
	}
	item, found, err := s.Queue.Get(ctx, itemID)
	if err != nil {
		return 0, err
	}
	if !found {
		return StatusNotPending, nil
	}
	if item.Decided != nil {
		return StatusAlreadyDecided, nil
	}
	if err := s.Sender.SignalDecision(ctx, item.Request.RunID, d); err != nil {
		return 0, err
	}
	// Queue hygiene only (the workflow signal is the truth): a failure here
	// must not turn a delivered decision into an error for the operator.
	if err := s.Queue.MarkDecided(ctx, itemID, d); err != nil {
		s.Log.Warn("approval decided but queue mark failed", "item", itemID, "err", err)
	}
	s.Log.Info("approval decided", "item", itemID, "run", item.Request.RunID,
		"approved", d.Approved, "by", d.DecidedBy)
	return StatusDecided, nil
}
