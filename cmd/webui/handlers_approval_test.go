package main

// HTTP-level tests for the WP-7 approval pages (handlers_approval.go).
// The Temporal sender is swapped via approvalSenderOverride, so nothing
// leaves the process.

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/fedorenko-sv/forge/internal/approval"
	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/registry"
)

type recSender struct {
	mu   sync.Mutex
	sigs []domain.ApprovalDecision
	runs []string
}

func (r *recSender) SignalDecision(_ context.Context, runID string, d domain.ApprovalDecision) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs = append(r.runs, runID)
	r.sigs = append(r.sigs, d)
	return nil
}

func (r *recSender) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sigs)
}

func newApprovalTestServer(t *testing.T) (http.Handler, approval.Queue, *recSender) {
	t.Helper()
	s := &recSender{}
	approvalSenderOverride = s
	t.Cleanup(func() { approvalSenderOverride = nil })

	a := &app{
		log:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		queue: approval.NewRegistryQueue(registry.NewMem()), // production backend
	}
	mux := http.NewServeMux()
	registerApprovalRoutes(mux, a)
	return mux, a.queue, s
}

func do(t *testing.T, h http.Handler, method, path string, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req := httptest.NewRequest(method, path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestApprovalsListAndDetail(t *testing.T) {
	h, q, _ := newApprovalTestServer(t)
	ctx := context.Background()
	id, err := q.Enqueue(ctx, domain.ApprovalRequest{
		RunID: "forge-run-web", TaskID: "t-web",
		BaseURL: "http://localhost:8095/forge-run-web/", Summary: "QA: 6/6 pass",
	})
	if err != nil || id != "forge-run-web" {
		t.Fatalf("enqueue: id=%q err=%v", id, err)
	}

	rec := do(t, h, "GET", "/approvals", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("list code=%d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"forge-run-web", "t-web", "/approvals/forge-run-web"} {
		if !strings.Contains(body, want) {
			t.Errorf("list page missing %q", want)
		}
	}

	rec = do(t, h, "GET", "/approvals/forge-run-web", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail code=%d", rec.Code)
	}
	body = rec.Body.String()
	for _, want := range []string{"http://localhost:8095/forge-run-web/", "QA: 6/6 pass", `name="feedback"`, `value="approve"`, `value="reject"`} {
		if !strings.Contains(body, want) {
			t.Errorf("detail page missing %q", want)
		}
	}

	if rec := do(t, h, "GET", "/approvals/nope", nil); rec.Code != http.StatusNotFound {
		t.Errorf("unknown id code=%d, want 404", rec.Code)
	}
}

func noteOf(t *testing.T, loc string) string {
	t.Helper()
	u, err := url.Parse(loc)
	if err != nil {
		t.Fatalf("bad redirect %q: %v", loc, err)
	}
	return u.Query().Get("note")
}

func TestDecideApproveFlowEndToEnd(t *testing.T) {
	h, q, sender := newApprovalTestServer(t)
	ctx := context.Background()
	if _, err := q.Enqueue(ctx, domain.ApprovalRequest{RunID: "forge-run-a", TaskID: "t"}); err != nil {
		t.Fatal(err)
	}

	rec := do(t, h, "POST", "/approvals/forge-run-a/decide", url.Values{"action": {"approve"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("decide code=%d body=%s", rec.Code, rec.Body.String())
	}
	loc := rec.Header().Get("Location")
	note := noteOf(t, loc)
	if !strings.HasPrefix(loc, "/approvals?") || !strings.Contains(note, "одобрено") {
		t.Fatalf("redirect=%q note=%q, want list page with approved note", loc, note)
	}
	if sender.calls() != 1 {
		t.Fatalf("signals=%d", sender.calls())
	}
	if sender.runs[0] != "forge-run-a" || !sender.sigs[0].Approved || sender.sigs[0].DecidedBy != "web" {
		t.Errorf("signal=(run=%q dec=%+v)", sender.runs[0], sender.sigs[0])
	}

	// Double submit (back button / double click): idempotent note, no second
	// signal — the web twin of R8.
	rec = do(t, h, "POST", "/approvals/forge-run-b/decide", url.Values{"action": {"reject"}, "feedback": {"too late"}})
	if sender.calls() != 1 {
		t.Fatalf("second decide sent a signal (%d)", sender.calls())
	}
	if note := noteOf(t, rec.Header().Get("Location")); !strings.Contains(note, "уже решено") {
		t.Errorf("second decide note=%q, want already-decided", note)
	}
	// Detail of a decided item: gone from the queue => 404.
	if rec := do(t, h, "GET", "/approvals/forge-run-web", nil); rec.Code != http.StatusNotFound {
		t.Errorf("decided detail code=%d, want 404", rec.Code)
	}
}

func TestDecideRejectRequiresFeedback(t *testing.T) {
	h, q, sender := newApprovalTestServer(t)
	ctx := context.Background()
	if _, err := q.Enqueue(ctx, domain.ApprovalRequest{RunID: "forge-run-b", TaskID: "t"}); err != nil {
		t.Fatal(err)
	}

	// Reject without feedback: bounced to the detail page with a note,
	// nothing signalled, queue untouched.
	rec := do(t, h, "POST", "/approvals/forge-run-b/decide", url.Values{"action": {"reject"}, "feedback": {"  "}})
	if rec.Code != http.StatusSeeOther || !strings.Contains(noteOf(t, rec.Header().Get("Location")), "нужен фидбек") {
		t.Fatalf("code=%d loc=%q", rec.Code, rec.Header().Get("Location"))
	}
	if sender.calls() != 0 {
		t.Fatal("invalid reject must not signal")
	}

	rec = do(t, h, "POST", "/approvals/forge-run-b/decide", url.Values{"action": {"reject"}, "feedback": {"перебрать шапку"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("valid reject code=%d", rec.Code)
	}
	if sender.calls() != 1 || sender.sigs[0].Approved || sender.sigs[0].Feedback != "перебрать шапку" {
		t.Fatalf("reject signal wrong: %+v", sender.sigs)
	}
}

func TestDecideUnknownItemNoop(t *testing.T) {
	h, _, sender := newApprovalTestServer(t)
	rec := do(t, h, "POST", "/approvals/apr-999999/decide", url.Values{"action": {"approve"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("code=%d", rec.Code)
	}
	if note := noteOf(t, rec.Header().Get("Location")); !strings.Contains(note, "уже решено") {
		t.Errorf("unknown id should explain no-op, note=%q", note)
	}
	if sender.calls() != 0 {
		t.Fatal("unknown id must never signal")
	}
}
