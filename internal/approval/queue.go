// Package approval holds the human-in-the-loop queue contract shared by the
// web UI and the Telegram bot (WP-7 owns both channels; the interface and the
// in-memory backend below are the frozen seam).
package approval

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// Queue is the approval queue contract.
//
// Decision flow: a channel (web or Telegram) calls Decide; the channel
// implementation must then send the domain.ApprovalDecision to the workflow as
// the Temporal signal "approval.decided" (client.SignalWorkflow). Signal
// delivery, not the queue, is the source of truth; first signal wins (R8).
//
// WP-7: RegistryQueue (Postgres-backed, shared across processes) replaces Mem.
type Queue interface {
	// Enqueue adds a pending approval request, returns item id.
	Enqueue(ctx context.Context, req domain.ApprovalRequest) (string, error)
	// List returns pending requests, oldest first.
	List(ctx context.Context) ([]Item, error)
	// Get fetches one item by id.
	Get(ctx context.Context, id string) (Item, bool, error)
	// MarkDecided flags the item as decided (UI hygiene; not the source of truth).
	MarkDecided(ctx context.Context, id string, d domain.ApprovalDecision) error
}

// Item is a queue entry with its id.
type Item struct {
	ID      string                   `json:"id"`
	Request domain.ApprovalRequest   `json:"request"`
	Decided *domain.ApprovalDecision `json:"decided,omitempty"`
}

// Mem is the in-process Queue for tests and single-binary dev mode.
type Mem struct {
	mu    sync.RWMutex
	seq   atomic.Int64
	items []Item
	index map[string]int
}

// NewMem builds an empty in-memory queue.
func NewMem() *Mem {
	return &Mem{index: map[string]int{}}
}

// Enqueue implements Queue.
func (m *Mem) Enqueue(_ context.Context, req domain.ApprovalRequest) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	id := fmt.Sprintf("apr-%06d", m.seq.Add(1))
	m.index[id] = len(m.items)
	m.items = append(m.items, Item{ID: id, Request: req})
	return id, nil
}

// List implements Queue (undecided first, oldest first).
func (m *Mem) List(_ context.Context) ([]Item, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]Item, 0, len(m.items))
	for _, it := range m.items {
		if it.Decided == nil {
			out = append(out, it)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// Get implements Queue.
func (m *Mem) Get(_ context.Context, id string) (Item, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	i, ok := m.index[id]
	if !ok {
		return Item{}, false, nil
	}
	return m.items[i], true, nil
}

// MarkDecided implements Queue.
func (m *Mem) MarkDecided(_ context.Context, id string, d domain.ApprovalDecision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	i, ok := m.index[id]
	if !ok {
		return fmt.Errorf("approval: unknown item %q", id)
	}
	m.items[i].Decided = &d
	return nil
}
