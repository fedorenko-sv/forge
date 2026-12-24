package approval

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
)

// ---- shared test doubles ------------------------------------------------

type sentSignal struct {
	RunID    string
	Decision domain.ApprovalDecision
}

// mockSender is the Sender fake: records payloads, can be made to fail.
type mockSender struct {
	mu      sync.Mutex
	signals []sentSignal
	err     error
}

func (m *mockSender) SignalDecision(_ context.Context, runID string, d domain.ApprovalDecision) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.err != nil {
		return m.err
	}
	m.signals = append(m.signals, sentSignal{RunID: runID, Decision: d})
	return nil
}

func (m *mockSender) calls() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.signals)
}

func (m *mockSender) last(t *testing.T) sentSignal {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.signals) == 0 {
		t.Fatal("no signal recorded")
	}
	return m.signals[len(m.signals)-1]
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func fixedClock() time.Time { return time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC) }

// fakeTemporalClient embeds the frozen client interface and overrides only
// SignalWorkflow — proving TemporalSender's exact call shape.
type fakeTemporalClient struct {
	client.Client
	signalName string
	workflowID string
	runID      string
	arg        any
	err        error
}

func (f *fakeTemporalClient) SignalWorkflow(_ context.Context, workflowID, runID, signalName string, arg any) error {
	f.workflowID, f.runID, f.signalName, f.arg = workflowID, runID, signalName, arg
	return f.err
}

// ---- tests ----------------------------------------------------------------

func TestServiceDecideHappyApprove(t *testing.T) {
	ctx := context.Background()
	q := NewMem()
	if _, err := q.Enqueue(ctx, req("forge-run-1", "t1")); err != nil {
		t.Fatal(err)
	}
	s := &mockSender{}
	svc := NewService(q, s, discardLogger())
	svc.Now = fixedClock

	st, err := svc.Decide(ctx, "apr-000001", domain.ApprovalDecision{Approved: true, DecidedBy: "web"})
	if err != nil || st != StatusDecided {
		t.Fatalf("st=%v err=%v", st, err)
	}
	sig := s.last(t)
	if sig.RunID != "forge-run-1" {
		t.Errorf("signal target run=%q", sig.RunID)
	}
	if !sig.Decision.Approved || sig.Decision.DecidedBy != "web" {
		t.Errorf("payload=%+v", sig.Decision)
	}
	if !sig.Decision.DecidedAt.Equal(fixedClock()) {
		t.Errorf("DecidedAt must be backfilled from clock, got %v", sig.Decision.DecidedAt)
	}
	// Queue hygiene: the item now carries the decision.
	it, found, err := q.Get(ctx, "apr-000001")
	if err != nil || !found || it.Decided == nil {
		t.Fatalf("item must be marked decided: found=%v err=%v", found, err)
	}
}

func TestServiceDecideRejectCarriesFeedback(t *testing.T) {
	ctx := context.Background()
	q := NewMem()
	id, _ := q.Enqueue(ctx, req("forge-run-2", "t2"))
	s := &mockSender{}
	svc := NewService(q, s, discardLogger())

	st, err := svc.Decide(ctx, id, domain.ApprovalDecision{Approved: false, Feedback: "форма не отправляет", DecidedBy: "telegram:@op"})
	if err != nil || st != StatusDecided {
		t.Fatalf("st=%v err=%v", st, err)
	}
	sig := s.last(t)
	if sig.Decision.Feedback != "форма не отправляет" || sig.Decision.Approved {
		t.Errorf("reject payload lost feedback: %+v", sig.Decision)
	}
}

func TestServiceRejectWithoutFeedbackIsRejected(t *testing.T) {
	ctx := context.Background()
	q := NewMem()
	id, _ := q.Enqueue(ctx, req("forge-run-3", "t3"))
	s := &mockSender{}
	svc := NewService(q, s, discardLogger())

	_, err := svc.Decide(ctx, id, domain.ApprovalDecision{Approved: false, DecidedBy: "web"})
	if !errors.Is(err, ErrInvalidDecision) {
		t.Fatalf("want ErrInvalidDecision, got %v", err)
	}
	if s.calls() != 0 {
		t.Fatal("invalid decision must never reach the workflow")
	}
}

func TestServiceDoubleDecideSendsOnce(t *testing.T) {
	// R8 at the channel layer: whatever the second channel (web vs tg) does,
	// our side signals once; the workflow only ever sees the first decision.
	ctx := context.Background()
	q := NewMem()
	id, _ := q.Enqueue(ctx, req("forge-run-4", "t4"))
	s := &mockSender{}
	svc := NewService(q, s, discardLogger())

	if st, err := svc.Decide(ctx, id, okDecision()); err != nil || st != StatusDecided {
		t.Fatalf("first: st=%v err=%v", st, err)
	}
	st, err := svc.Decide(ctx, id, domain.ApprovalDecision{Approved: false, Feedback: "opinionated late reject", DecidedBy: "telegram:@other"})
	if err != nil {
		t.Fatalf("second decide returned error: %v", err)
	}
	if st != StatusAlreadyDecided {
		t.Fatalf("second status=%v, want already-decided", st)
	}
	if s.calls() != 1 {
		t.Fatalf("signals=%d, want 1", s.calls())
	}
	if got := s.last(t).Decision; !got.Approved {
		t.Fatal("first decision (approve) must be the one that was sent")
	}
}

func TestServiceUnknownItemIsNoop(t *testing.T) {
	s := &mockSender{}
	svc := NewService(NewMem(), s, discardLogger())
	st, err := svc.Decide(context.Background(), "apr-999999", okDecision())
	if err != nil {
		t.Fatalf("unknown id must be an idempotent no-op, got err %v", err)
	}
	if st != StatusNotPending {
		t.Fatalf("st=%v", st)
	}
	if s.calls() != 0 {
		t.Fatal("no signal for unknown id")
	}
}

func TestServiceSignalErrorPropagates(t *testing.T) {
	ctx := context.Background()
	q := NewMem()
	id, _ := q.Enqueue(ctx, req("forge-run-5", "t5"))
	s := &mockSender{err: errors.New("temporal down")}
	svc := NewService(q, s, discardLogger())

	_, err := svc.Decide(ctx, id, okDecision())
	if err == nil {
		t.Fatal("signal failure must surface so the operator retries")
	}
	// Failed signal => queue untouched => the same item can be decided later.
	it, found, _ := q.Get(ctx, id)
	if !found || it.Decided != nil {
		t.Fatal("queue must stay undecided after failed signal")
	}
}

func TestTemporalSenderCallShape(t *testing.T) {
	fc := &fakeTemporalClient{}
	d := domain.ApprovalDecision{Approved: true, DecidedBy: "web", DecidedAt: fixedClock()}
	if err := NewTemporalSender(fc).SignalDecision(context.Background(), "forge-run-9", d); err != nil {
		t.Fatal(err)
	}
	if fc.signalName != orchestrator.SignalApprovalDecided {
		t.Errorf("signal=%q want %q", fc.signalName, orchestrator.SignalApprovalDecided)
	}
	if fc.workflowID != "forge-run-9" || fc.runID != "" {
		t.Errorf("target wf=%q run=%q, want workflow-id addressing", fc.workflowID, fc.runID)
	}
	got, ok := fc.arg.(domain.ApprovalDecision)
	if !ok || got != d {
		t.Errorf("arg=%T %+v", fc.arg, fc.arg)
	}

	if err := NewTemporalSender(nil).SignalDecision(context.Background(), "r", d); err == nil {
		t.Error("nil client must error, not panic")
	}
	fc.err = errors.New("boom")
	if err := NewTemporalSender(fc).SignalDecision(context.Background(), "r", d); err == nil {
		t.Error("temporal error must propagate")
	}
}
