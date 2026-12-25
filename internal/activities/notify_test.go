package activities

import (
	"context"
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/approval"
	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/domain"
)

// WP-10: RequestApproval must hand the queue the phone-openable preview URL
// (FORGE_PUBLIC_BASE_URL host) while leaving the input untouched for the
// caller, and carry the card fields through.
func TestRequestApprovalPublicizesPreviewURL(t *testing.T) {
	q := approval.NewMem()
	f := New(Deps{
		Cfg:   &config.Config{PublicBaseURL: "http://crl-ws-25:8095/"},
		Queue: q,
	}, quietLog())

	in := domain.ApprovalRequest{
		RunID: "run-10", TaskID: "t10",
		BaseURL:        "http://host.docker.internal:8095/run-10/",
		Brief:          "лендинг",
		ScreenshotPath: "qa/00.png",
		QAPassed:       2, QATotal: 2, CostRubles: 3.1, Attempts: 7,
	}
	id, err := f.RequestApproval(context.Background(), in)
	if err != nil || id == "" {
		t.Fatalf("RequestApproval: id=%q err=%v", id, err)
	}
	if in.BaseURL != "http://host.docker.internal:8095/run-10/" {
		t.Errorf("input BaseURL mutated: %q", in.BaseURL)
	}

	items, err := q.List(context.Background())
	if err != nil || len(items) != 1 {
		t.Fatalf("queue items=%d err=%v", len(items), err)
	}
	got := items[0].Request
	if got.BaseURL != "http://crl-ws-25:8095/run-10/" {
		t.Errorf("queued BaseURL=%q, want public host", got.BaseURL)
	}
	if got.Brief != "лендинг" || got.ScreenshotPath != "qa/00.png" ||
		got.QAPassed != 2 || got.QATotal != 2 || got.CostRubles != 3.1 || got.Attempts != 7 {
		t.Errorf("card fields lost through the queue: %+v", got)
	}
}

// Nil-Cfg deps (unit-test wiring) must not panic and must keep the URL.
func TestRequestApprovalWithoutConfig(t *testing.T) {
	q := approval.NewMem()
	f := New(Deps{Queue: q}, quietLog())
	if _, err := f.RequestApproval(context.Background(), domain.ApprovalRequest{
		RunID: "run-11", TaskID: "t11", BaseURL: "http://localhost:8095/run-11/",
	}); err != nil {
		t.Fatal(err)
	}
	items, _ := q.List(context.Background())
	// No config => PublicizeURL's default host applies (spec default).
	if !strings.HasPrefix(items[0].Request.BaseURL, "http://crl-ws-25:8095/") {
		t.Errorf("queued BaseURL=%q", items[0].Request.BaseURL)
	}
}
