package activities

import (
	"context"
	"fmt"

	"github.com/fedorenko-sv/forge/internal/approval"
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
//
// WP-10: the queue payload carries the card data the workflow put in
// domain.ApprovalRequest (brief, screenshot path, QA counters, cost,
// attempts), and BaseURL is rewritten to FORGE_PUBLIC_BASE_URL so the link
// opens from a phone. The deploy/QA stage keeps FORGE_DEPLOY_BASE_URL for
// in-container addressing — only the queue/card copy is publicized.
func (f *Forge) RequestApproval(ctx context.Context, in domain.ApprovalRequest) (string, error) {
	in.BaseURL = approval.PublicizeURL(in.BaseURL, f.publicBaseURL())
	id, err := f.deps.Queue.Enqueue(ctx, in)
	if err != nil {
		return "", fmt.Errorf("enqueue approval: %w", err)
	}
	f.log.Info("approval requested", "run", in.RunID, "queue_item", id,
		"queue_backend", fmt.Sprintf("%T", f.deps.Queue),
		"preview", in.BaseURL, "screenshot", in.ScreenshotPath)
	return id, nil
}

// publicBaseURL reads FORGE_PUBLIC_BASE_URL with a nil-Cfg guard (unit tests
// build Deps without config); "" leaves the request URL untouched.
func (f *Forge) publicBaseURL() string {
	if f.deps.Cfg == nil {
		return ""
	}
	return f.deps.Cfg.PublicBaseURL
}
