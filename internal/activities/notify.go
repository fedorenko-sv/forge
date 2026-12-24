package activities

import (
	"context"
	"fmt"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// RequestApproval enqueues the approval request and returns the queue item id.
// The decision itself arrives as the "approval.decided" Temporal signal —
// sent by the web UI or the Telegram bot (WP-7); this activity only notifies.
//
// STUB (partial WP-7): enqueues into the in-memory queue (works end-to-end
// against the web UI when both run in ONE process, e.g. tests) — but the
// production wiring is registry-backed so the web UI process (separate binary)
// sees the same queue, plus the Telegram channel. WP-7 replaces the queue
// implementation via activities.Deps.Queue, NOT this method's signature.
func (f *Forge) RequestApproval(ctx context.Context, in domain.ApprovalRequest) (string, error) {
	id, err := f.deps.Queue.Enqueue(ctx, in)
	if err != nil {
		return "", fmt.Errorf("enqueue approval: %w", err)
	}
	f.log.Info("approval requested (queue backend may be STUB until WP-7)",
		"run", in.RunID, "queue_item", id)
	return id, nil
}
