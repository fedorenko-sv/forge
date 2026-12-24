package report

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	enumpb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"
	"google.golang.org/protobuf/encoding/protojson"
)

const fixturePath = "testdata/history_7stages.json"

// TestFixtureRoundTrip regenerates (FORGE_W8_FIXTURE=1) or re-verifies that
// testdata/history_7stages.json still round-trips the same events the builder
// fixture produces — keeping the checked-in history honest.
func TestFixtureRoundTrip(t *testing.T) {
	events := sevenStageEvents(t)
	m := protojson.MarshalOptions{}
	var buf bytes.Buffer
	for _, ev := range events {
		s, err := m.Marshal(ev)
		if err != nil {
			t.Fatalf("protojson marshal: %v", err)
		}
		buf.Write(s)
		buf.WriteString("\n")
	}
	if os.Getenv("FORGE_W8_FIXTURE") == "1" {
		if err := os.MkdirAll(filepath.Dir(fixturePath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(fixturePath, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("wrote %s", fixturePath)
		return
	}
	raw, err := os.ReadFile(fixturePath)
	if os.IsNotExist(err) {
		t.Skipf("%s missing — run FORGE_W8_FIXTURE=1 go test -run TestFixtureRoundTrip", fixturePath)
	} else if err != nil {
		t.Fatal(err)
	}
	var loaded []*historypb.HistoryEvent
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var ev historypb.HistoryEvent
		if err := (protojson.UnmarshalOptions{}).Unmarshal(line, &ev); err != nil {
			t.Fatalf("protojson unmarshal %q: %v", line, err)
		}
		loaded = append(loaded, &ev)
	}
	if len(loaded) != len(events) {
		t.Fatalf("fixture has %d events, builder produces %d", len(loaded), len(events))
	}
	for i := range loaded {
		if loaded[i].GetEventId() != events[i].GetEventId() ||
			loaded[i].GetEventType() != events[i].GetEventType() ||
			!loaded[i].GetEventTime().AsTime().Equal(events[i].GetEventTime().AsTime()) {
			t.Errorf("event %d differs: fixture id=%d type=%v time=%v vs built id=%d type=%v time=%v",
				i, loaded[i].GetEventId(), loaded[i].GetEventType(), loaded[i].GetEventTime(),
				events[i].GetEventId(), events[i].GetEventType(), events[i].GetEventTime())
		}
	}
}

func assertFullSevenStageReport(t *testing.T, rep *Report) {
	t.Helper()
	if rep.RunID != "forge-run-t1" {
		t.Errorf("run id = %q", rep.RunID)
	}
	if rep.Status != "done" {
		t.Errorf("status = %q, want done", rep.Status)
	}
	if rep.TaskID != "t1" || rep.Kind != "landing" || rep.Brief == "" {
		t.Errorf("task info not extracted: %+v", rep)
	}
	if len(rep.History) != 7 {
		t.Fatalf("history has %d sections, want 7: %+v", len(rep.History), rep.History)
	}
	wantStages := []string{"Score", "Plan", "Spec", "Codegen", "Deploy", "BrowserQA", "RequestApproval"}
	for i, want := range wantStages {
		got := rep.History[i]
		if got.Stage != want {
			t.Fatalf("section %d stage = %q, want %q", i, got.Stage, want)
		}
		if got.Status != "succeeded" {
			t.Errorf("stage %s status = %q, want succeeded", want, got.Status)
		}
		if got.ScheduledAt == nil || got.StartedAt == nil || got.CompletedAt == nil {
			t.Errorf("stage %s missing timestamps: %+v", want, got)
		}
		if got.DurationSeconds <= 0 || got.DurationSeconds > 120 {
			t.Errorf("stage %s duration = %v, want (0,120]", want, got.DurationSeconds)
		}
		if got.Input == nil || got.Output == nil {
			t.Errorf("stage %s missing input/output", want)
		}
	}
	// Codegen ran twice (transient failure then success).
	cg := rep.History[3]
	if cg.Attempts != 2 {
		t.Errorf("Codegen attempts = %d, want 2", cg.Attempts)
	}
	if cg.LastStartedAt == nil || !cg.LastStartedAt.After(*cg.StartedAt) {
		t.Errorf("Codegen retry timestamps not distinguished: %+v", cg)
	}
	if cg.DurationSeconds < 1.5 || cg.DurationSeconds > 2.5 {
		t.Errorf("Codegen duration = %v, want final-attempt duration (~2s), not total incl. retry", cg.DurationSeconds)
	}
	// Summaries from the domain contracts.
	if s := rep.History[0].Summary; s == "" || s != "score=0.82 — clear scope" {
		t.Errorf("Score summary = %q", s)
	}
	if s := rep.History[5].Summary; s != "all mandatory criteria hold" {
		t.Errorf("BrowserQA summary = %q", s)
	}
	if s := rep.History[6].Summary; s != "queue-item-9" {
		t.Errorf("RequestApproval summary = %q", s)
	}
	// BaseURL from Deploy output, cost + regens from RunOutcome.
	if rep.BaseURL != "http://localhost:8095/forge-run-t1/" {
		t.Errorf("base url = %q", rep.BaseURL)
	}
	if rep.CostRubles != 4.2 || rep.TokensIn != 11900 || rep.TokensOut != 4750 {
		t.Errorf("cost = %+v", rep)
	}
	// Media: QA screenshots + codegen FileRefs → jailed /files URLs (B1).
	wantMedia := map[string]string{
		"qa/hero.png":         "/files/forge-run-t1/qa/hero.png",
		"qa/menu.png":         "/files/forge-run-t1/qa/menu.png",
		"artifact":            "/files/forge-run-t1/artifact",
		"artifact/index.html": "/files/forge-run-t1/artifact/index.html",
	}
	for rel, url := range wantMedia {
		if got := rep.Media[rel]; got != url {
			t.Errorf("media[%q] = %q, want %q (all: %v)", rel, got, url, rep.Media)
		}
	}
	if rep.Outcome == nil || rep.Outcome["status"] != "done" {
		t.Errorf("outcome not captured: %v", rep.Outcome)
	}
}

func TestBuildFromEvents_FullSevenStageReport(t *testing.T) {
	rep, err := BuildFromEvents("forge-run-t1", sevenStageEvents(t))
	if err != nil {
		t.Fatal(err)
	}
	assertFullSevenStageReport(t, rep)
}

func TestBuildFromFixture_FullSevenStageReport(t *testing.T) {
	raw, err := os.ReadFile(fixturePath)
	if os.IsNotExist(err) {
		t.Skipf("%s missing — run FORGE_W8_FIXTURE=1 go test -run TestFixtureRoundTrip", fixturePath)
	} else if err != nil {
		t.Fatal(err)
	}
	var events []*historypb.HistoryEvent
	for _, line := range bytes.Split(bytes.TrimSpace(raw), []byte("\n")) {
		var ev historypb.HistoryEvent
		if err := (protojson.UnmarshalOptions{}).Unmarshal(line, &ev); err != nil {
			t.Fatalf("protojson unmarshal: %v", err)
		}
		events = append(events, &ev)
	}
	rep, err := BuildFromEvents("forge-run-t1", events)
	if err != nil {
		t.Fatal(err)
	}
	assertFullSevenStageReport(t, rep)
}

// fakeIterator implements client.HistoryEventIterator.
type fakeIterator struct {
	events []*historypb.HistoryEvent
	i      int
	err    error
}

func (f *fakeIterator) HasNext() bool { return f.i < len(f.events) }
func (f *fakeIterator) Next() (*historypb.HistoryEvent, error) {
	if f.err != nil {
		return nil, f.err
	}
	ev := f.events[f.i]
	f.i++
	return ev, nil
}

type fakeClient struct {
	iter client.HistoryEventIterator
}

func (f fakeClient) GetWorkflowHistory(_ context.Context, _, _ string, _ bool, _ enumpb.HistoryEventFilterType) client.HistoryEventIterator {
	return f.iter
}

func TestTemporalBuilder_Build(t *testing.T) {
	b := NewTemporalBuilder(fakeClient{iter: &fakeIterator{events: sevenStageEvents(t)}}, nil)
	rep, err := b.Build(context.Background(), "forge-run-t1")
	if err != nil {
		t.Fatal(err)
	}
	assertFullSevenStageReport(t, rep)
}

func TestBuildFromEvents_StillRunning(t *testing.T) {
	events := sevenStageEvents(t)
	// cut everything from the RequestApproval schedule onwards:
	var cut []*historypb.HistoryEvent
	for _, ev := range events {
		if a := ev.GetActivityTaskScheduledEventAttributes(); a != nil && a.GetActivityType().GetName() == "RequestApproval" {
			break
		}
		if ev.GetEventType() == enumpb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED {
			continue
		}
		cut = append(cut, ev)
	}
	rep, err := BuildFromEvents("forge-run-t1", cut)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != "running" {
		t.Errorf("status = %q, want running", rep.Status)
	}
	if len(rep.History) != 6 {
		t.Fatalf("sections = %d, want 6 (RequestApproval never scheduled)", len(rep.History))
	}
}

func TestBuildFromEvents_WorkflowFailed(t *testing.T) {
	events := sevenStageEvents(t)
	events = events[:len(events)-1] // drop WorkflowExecutionCompleted
	ev := &historypb.HistoryEvent{EventId: 999, EventType: enumpb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED}
	ev.Attributes = &historypb.HistoryEvent_WorkflowExecutionFailedEventAttributes{
		WorkflowExecutionFailedEventAttributes: &historypb.WorkflowExecutionFailedEventAttributes{
			Failure: &failurepb.Failure{Message: "stage Codegen: Timeouts / retries exhausted"},
		},
	}
	events = append(events, ev)
	rep, err := BuildFromEvents("forge-run-t1", events)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Status != "failed" {
		t.Errorf("status = %q, want failed", rep.Status)
	}
	if rep.ErrorNote == "" {
		t.Error("error note missing")
	}
}

func TestCleanRel(t *testing.T) {
	ok := []struct{ in, want string }{
		{"qa/hero.png", "qa/hero.png"},
		{"qa//hero.png", "qa/hero.png"},
		{`qa\hero.png`, "qa/hero.png"},
		{"./qa/hero.png", "qa/hero.png"},
		{"qa/../menu.png", "menu.png"},
	}
	for _, c := range ok {
		if got, good := cleanRel(c.in); !good || got != c.want {
			t.Errorf("cleanRel(%q) = %q,%v want %q,true", c.in, got, good, c.want)
		}
	}
	bad := []string{"", "  ", "/abs/path", "C:/evil", "../escape", "qa/../../escape", "/"}
	for _, in := range bad {
		if got, good := cleanRel(in); good {
			t.Errorf("cleanRel(%q) = %q,true — must be rejected", in, got)
		}
	}
}

func TestSummarizeFallback(t *testing.T) {
	if got := summarize("X", nil); got != "" {
		t.Errorf("nil output: %q", got)
	}
	if got := summarize("X", map[string]any{"zeta": 1, "alpha": 2}); got != "alpha, zeta" {
		t.Errorf("fallback keys: %q", got)
	}
}
