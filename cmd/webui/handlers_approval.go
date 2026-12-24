// Package main — WP-7 approval pages (docs/PLAN.md WP-7):
//
//	GET  /approvals               pending queue (queue.List)
//	GET  /approvals/{id}          detail: summary + BaseURL + approve/reject forms
//	POST /approvals/{id}/decide   form(action=approve|reject, feedback); sends the
//	                              Temporal signal via approval.Service, then marks
//	                              the queue item. Repeats render "уже решено" (R8).
//
// Server-side html/template only (frozen UI decision: no JS build).
package main

import (
	"errors"
	"html/template"
	"net/http"
	"net/url"
	"strings"

	"github.com/fedorenko-sv/forge/internal/approval"
	"github.com/fedorenko-sv/forge/internal/domain"
)

// approvalSenderOverride swaps the Temporal sender in tests (nil in
// production). Keeping it a package var avoids touching the frozen app
// struct in main.go.
var approvalSenderOverride approval.Sender

// approvalService builds the decide pipeline for this request: queue from
// the app bag, signal sender from the Temporal client.
func (a *app) approvalService() *approval.Service {
	var sender approval.Sender = approval.NewTemporalSender(a.temporal)
	if approvalSenderOverride != nil {
		sender = approvalSenderOverride
	}
	return approval.NewService(a.queue, sender, a.log)
}

type approvalPage struct {
	Title   string
	Items   []approval.Item
	Item    *approval.Item
	Note    string
	NoteErr bool
}

func registerApprovalRoutes(mux *http.ServeMux, a *app) {
	pages := template.Must(template.New("approval").Funcs(template.FuncMap{
		"approved": func(i approval.Item) bool { return i.Decided != nil && i.Decided.Approved },
	}).Parse(approvalTmpl))
	render := func(w http.ResponseWriter, status int, p approvalPage) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		if err := pages.ExecuteTemplate(w, "page", p); err != nil {
			a.log.Error("approval template", "err", err)
		}
	}

	mux.HandleFunc("GET /approvals", func(w http.ResponseWriter, r *http.Request) {
		items, err := a.queue.List(r.Context())
		if err != nil {
			render(w, http.StatusInternalServerError, approvalPage{Title: "Approval-очередь", Note: "очередь недоступна: " + err.Error(), NoteErr: true})
			return
		}
		render(w, http.StatusOK, approvalPage{Title: "Approval-очередь", Items: items, Note: r.URL.Query().Get("note")})
	})

	mux.HandleFunc("GET /approvals/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		item, found, err := a.queue.Get(r.Context(), id)
		if err != nil {
			render(w, http.StatusInternalServerError, approvalPage{Title: "Approval " + id, Note: err.Error(), NoteErr: true})
			return
		}
		if !found {
			render(w, http.StatusNotFound, approvalPage{Title: "Approval " + id, Note: "обращение не найдено или уже решено"})
			return
		}
		render(w, http.StatusOK, approvalPage{Title: "Approval " + id, Item: &item, Note: r.URL.Query().Get("note")})
	})

	mux.HandleFunc("POST /approvals/{id}/decide", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		action := r.FormValue("action")
		d := domain.ApprovalDecision{
			Approved:  action == "approve",
			Feedback:  strings.TrimSpace(r.FormValue("feedback")),
			DecidedBy: "web",
		}
		status, err := a.approvalService().Decide(r.Context(), id, d)
		switch {
		case err != nil && errors.Is(err, approval.ErrInvalidDecision):
			http.Redirect(w, r, "/approvals/"+id+"?note="+url.QueryEscape("нужен фидбек для reject"), http.StatusSeeOther)
		case err != nil:
			// Signal delivery failed (e.g. Temporal down): the queue stays
			// untouched, so the operator can simply retry. 502, no redirect.
			a.log.Error("approval decide failed", "item", id, "err", err)
			render(w, http.StatusBadGateway, approvalPage{
				Title: "Approval " + id,
				Note:  "сигнал не отправлен (" + err.Error() + ") — повторите решение", NoteErr: true,
			})
		case status == approval.StatusDecided:
			verb := "отклонено (фидбек ушёл в workflow)"
			if d.Approved {
				verb = "одобрено"
			}
			a.log.Info("web approval decided", "item", id, "approved", d.Approved)
			http.Redirect(w, r, "/approvals?note="+url.QueryEscape("обращение "+id+" "+verb), http.StatusSeeOther)
		default: // already decided / not pending — R8 idempotent no-op
			http.Redirect(w, r, "/approvals?note="+url.QueryEscape("обращение "+id+" уже решено — сигнал не отправлен"), http.StatusSeeOther)
		}
	})

	a.log.Info("approval routes registered (WP-7)")
}

const approvalTmpl = `{{define "page"}}<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><title>{{.Title}}</title>
<style>
body{font-family:system-ui,sans-serif;margin:2rem auto;max-width:56rem;padding:0 1rem;background:#0f1115;color:#e6e6e6}
a{color:#7abaff}.card{border:1px solid #2a2f3a;border-radius:8px;padding:1rem;margin:.75rem 0;background:#171a21}
table{border-collapse:collapse;width:100%}td,th{padding:.4rem .6rem;border-bottom:1px solid #2a2f3a;text-align:left}
.note{padding:.6rem 1rem;border-radius:6px;background:#1d2430;margin-bottom:1rem}
.note.err{background:#3a1d24}
textarea{width:100%;height:4rem;background:#0f1115;color:#e6e6e6;border:1px solid #2a2f3a;border-radius:6px;padding:.5rem}
button{padding:.45rem 1rem;border-radius:6px;border:1px solid #2a2f3a;cursor:pointer;margin-right:.5rem}
.ok{background:#1d3a24;color:#c9f2d3}.no{background:#3a1d24;color:#f2c9cf}
code{background:#232834;padding:.1rem .35rem;border-radius:4px}
</style></head><body>
<h1>{{.Title}}</h1>
{{if .Note}}<div class="note{{if .NoteErr}} err{{end}}">{{.Note}}</div>{{end}}
{{if .Item}}
<div class="card">
<p><b>run:</b> <code>{{.Item.Request.RunID}}</code> · <b>task:</b> <code>{{.Item.Request.TaskID}}</code></p>
{{if .Item.Request.BaseURL}}<p><b>депло:</b> <a href="{{.Item.Request.BaseURL}}" target="_blank" rel="noopener">{{.Item.Request.BaseURL}}</a></p>{{end}}
<p><b>резюме QA:</b></p><p>{{.Item.Request.Summary}}</p>
<form method="post" action="/approvals/{{.Item.ID}}/decide">
<p><b>фидбек для reject</b> (обязателен при отклонении, уходит обратно в спецификацию):</p>
<textarea name="feedback" placeholder="что переделать"></textarea>
<div style="margin-top:.75rem">
<button class="ok" name="action" value="approve">Одобрить</button>
<button class="no" name="action" value="reject">Отклонить</button>
</div>
</form>
</div>
<p><a href="/approvals">← к очереди</a></p>
{{else}}
<table><tr><th>id</th><th>task</th><th>депло</th><th>резюме</th><th></th></tr>
{{range .Items}}<tr>
<td><code>{{.ID}}</code></td><td>{{.Request.TaskID}}</td>
<td>{{if .Request.BaseURL}}<a href="{{.Request.BaseURL}}" target="_blank" rel="noopener">открыть</a>{{else}}—{{end}}</td>
<td>{{.Request.Summary}}</td>
<td><a href="/approvals/{{.ID}}">решить →</a></td>
</tr>{{else}}<tr><td colspan="5">Очередь пуста — ожидаем прогонов до стадии approval.</td></tr>{{end}}
</table>
{{end}}
</body></html>{{end}}`
