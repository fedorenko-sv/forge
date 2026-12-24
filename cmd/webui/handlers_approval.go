package main

// registerApprovalRoutes is the WP-7 seam. Until WP-7 it serves placeholders.
//
// WP-7 must provide (docs/PLAN.md WP-7):
//   - GET  /approvals                 pending list (queue.List)
//   - POST /approvals/{id}/decide     form: approve|reject + feedback;
//       validates domain.ApprovalDecision, sends Temporal signal
//       "approval.decided" (payload domain.ApprovalDecision) via
//       a.temporal.SignalWorkflow(ctx, runID, "", orchestrator.SignalApprovalDecided, decision),
//       then queue.MarkDecided; double-decide shows "already decided" (R8).
//   - GET  /approvals/{id}            detail: verdict summary + link to BaseURL
import (
	"html/template"
	"net/http"
)

func registerApprovalRoutes(mux *http.ServeMux, a *app) {
	tpl := template.Must(template.New("p").Parse(
		`<h1>Approval queue</h1><p>{{.}}</p><p><a href="/">back</a></p>`))
	mux.HandleFunc("GET /approvals", func(w http.ResponseWriter, _ *http.Request) {
		_ = tpl.Execute(w, "WP-7 implements the approval queue (docs/PLAN.md)")
	})
	mux.HandleFunc("POST /approvals/decide", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "WP-7 implements decision handling", http.StatusNotImplemented)
	})
	a.log.Debug("approval routes: WP-7 placeholders")
}
