package activities

import (
	"context"
	"fmt"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// RequestApproval enqueues the approval request and returns the queue item id.
// The decision itself arrives as the "approval.decided" Temporal signal —
// sent by the web UI or the Telegram bot (approval.Service, WP-7); this
// activity only notifies.
//
// Status (WP-7 done): the channel side is complete (web + Telegram +
// RegistryQueue). The queue instance itself comes through Deps.Queue;
// cmd/worker/main.go still omits it, so worker defaults to in-process Mem
// (activities.New). Integrator: inject the shared registry-backed queue
// (approval.NewRegistryQueue(pg)) into Deps — exact snippet in
// docs/wps/wp-7-notes.md; this method's signature stays frozen either way.
func (f *Forge) RequestApproval(ctx context.Context, in domain.ApprovalRequest) (string, error) {
	id, err := f.deps.Queue.Enqueue(ctx, in)
	if err != nil {
		return "", fmt.Errorf("enqueue approval: %w", err)
	}
	f.log.Info("approval requested", "run", in.RunID, "queue_item", id,
		"queue_backend", fmt.Sprintf("%T", f.deps.Queue))
	return id, nil
}
