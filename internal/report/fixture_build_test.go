package report

import (
	"encoding/json"
	"strconv"
	"testing"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumpb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	timestamppb "google.golang.org/protobuf/types/known/timestamppb"
)

// This file builds a realistic happy-path history for run
// "forge-run-t1": 7 canonical stages, one transient Codegen retry, QA
// screenshots as FileRefs, and a RunOutcome workflow result. It doubles as
// the testdata fixture generator (FORGE_W8_FIXTURE=1 go test -run Fixture)
// so testdata/history_7stages.json stays a faithful serialization.

var fixtureBase = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

func jsonPayloads(t *testing.T, v any) *commonpb.Payloads {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal payload: %v", err)
	}
	return &commonpb.Payloads{Payloads: []*commonpb.Payload{{
		Metadata: map[string][]byte{"encoding": []byte("json/plain")},
		Data:     b,
	}}}
}

// eventBuilder keeps event ids and times monotonic like a real history.
type eventBuilder struct {
	t      *testing.T
	id     int64
	offset time.Duration
	events []*historypb.HistoryEvent
}

func (b *eventBuilder) ev(typ enumpb.EventType, attrs any) *historypb.HistoryEvent {
	b.id++
	b.offset += 2 * time.Second
	ev := &historypb.HistoryEvent{
		EventId:   b.id,
		EventTime: timestamppb.New(fixtureBase.Add(b.offset)),
		EventType: typ,
	}
	switch a := attrs.(type) {
	case *historypb.WorkflowExecutionStartedEventAttributes:
		ev.Attributes = &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{WorkflowExecutionStartedEventAttributes: a}
	case *historypb.ActivityTaskScheduledEventAttributes:
		ev.Attributes = &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{ActivityTaskScheduledEventAttributes: a}
	case *historypb.ActivityTaskStartedEventAttributes:
		ev.Attributes = &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{ActivityTaskStartedEventAttributes: a}
	case *historypb.ActivityTaskCompletedEventAttributes:
		ev.Attributes = &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{ActivityTaskCompletedEventAttributes: a}
	case *historypb.ActivityTaskFailedEventAttributes:
		ev.Attributes = &historypb.HistoryEvent_ActivityTaskFailedEventAttributes{ActivityTaskFailedEventAttributes: a}
	case *historypb.WorkflowExecutionCompletedEventAttributes:
		ev.Attributes = &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{WorkflowExecutionCompletedEventAttributes: a}
	default:
		b.t.Fatalf("unsupported attrs %T", attrs)
	}
	b.events = append(b.events, ev)
	return ev
}

// stage emits scheduled → started(attempt 1..) → completed for one activity
// (plus an optional failed first attempt when attempts > 1). Returns the
// scheduled event id.
func (b *eventBuilder) stage(scheduledID int64, stage string, input any, output any, attempts int, failFirst bool) int64 {
	b.offset += 30 * time.Second // scheduling gap ≈ real stage latency
	sc := b.ev(enumpb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED, &historypb.ActivityTaskScheduledEventAttributes{
		ActivityId: strconv.FormatInt(scheduledID, 10),
		ActivityType: &commonpb.ActivityType{
			Name: stage,
		},
		Input: jsonPayloads(b.t, input),
	})
	for a := 1; a <= attempts; a++ {
		st := b.ev(enumpb.EVENT_TYPE_ACTIVITY_TASK_STARTED, &historypb.ActivityTaskStartedEventAttributes{
			ScheduledEventId: sc.EventId,
			Attempt:          int32(a),
		})
		if failFirst && a < attempts {
			b.ev(enumpb.EVENT_TYPE_ACTIVITY_TASK_FAILED, &historypb.ActivityTaskFailedEventAttributes{
				ScheduledEventId: sc.EventId,
				StartedEventId:   st.EventId,
				Failure: &failurepb.Failure{
					Message: "transient: connection reset",
				},
			})
			continue
		}
		b.ev(enumpb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED, &historypb.ActivityTaskCompletedEventAttributes{
			ScheduledEventId: sc.EventId,
			StartedEventId:   st.EventId,
			Result:           jsonPayloads(b.t, output),
		})
	}
	return sc.EventId
}

func sevenStageEvents(t *testing.T) []*historypb.HistoryEvent {
	t.Helper()
	fileRef := func(rel, kind string, size int64) map[string]any {
		return map[string]any{"rel_path": rel, "kind": kind, "sha256": "ab12cd34", "size": size, "mime_type": "image/png"}
	}
	b := &eventBuilder{t: t}
	b.ev(enumpb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED, &historypb.WorkflowExecutionStartedEventAttributes{
		Input: jsonPayloads(t, map[string]any{
			"task":            map[string]any{"id": "t1", "brief": "landing for cafe Par", "kind": "landing"},
			"max_auto_regens": 2,
			"max_rejects":     2,
		}),
	})
	b.stage(1, "Score",
		map[string]any{"task": map[string]any{"id": "t1", "brief": "landing for cafe Par", "kind": "landing"}},
		map[string]any{"score": 0.82, "rationale": "clear scope", "cost": map[string]any{"tokens_in": 300, "tokens_out": 90, "rubles": 0.3, "estimated": true}}, 1, false)
	b.stage(2, "Plan",
		map[string]any{"run_id": "forge-run-t1", "task_id": "t1"},
		map[string]any{"stages": []any{}, "criteria": []any{}, "cost": map[string]any{"tokens_in": 500, "tokens_out": 220, "rubles": 0.5}}, 1, false)
	b.stage(3, "Spec",
		map[string]any{"run_id": "forge-run-t1"},
		map[string]any{"summary": "One-page landing for cafe 'Par'", "sections": []any{}, "cost": map[string]any{"tokens_in": 600, "tokens_out": 260, "rubles": 0.6}}, 1, false)
	b.stage(4, "Codegen",
		map[string]any{"run_id": "forge-run-t1"},
		map[string]any{
			"artifact": fileRef("artifact", "artifact-dir", 20480),
			"entry":    fileRef("artifact/index.html", "file", 5120),
			"cost":     map[string]any{"tokens_in": 9000, "tokens_out": 4000, "rubles": 1.8},
		}, 2, true) // attempt 1 fails transiently, attempt 2 succeeds
	b.stage(5, "Deploy",
		map[string]any{"run_id": "forge-run-t1"},
		map[string]any{"base_url": "http://localhost:8095/forge-run-t1/", "root_dir": "C:/workspace/forge-run-t1/artifact"}, 1, false)
	b.stage(6, "BrowserQA",
		map[string]any{"run_id": "forge-run-t1", "base_url": "http://localhost:8095/forge-run-t1/"},
		map[string]any{
			"verdict":     map[string]any{"pass": true, "summary": "all mandatory criteria hold", "checks": []any{}, "cost": map[string]any{"tokens_in": 1500, "tokens_out": 180, "rubles": 1.0, "estimated": true}},
			"screenshots": []any{fileRef("qa/hero.png", "screenshot", 81234), fileRef("qa/menu.png", "screenshot", 74120)},
		}, 1, false)
	b.stage(7, "RequestApproval",
		map[string]any{"run_id": "forge-run-t1", "base_url": "http://localhost:8095/forge-run-t1/"},
		"queue-item-9", 1, false)
	b.ev(enumpb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED, &historypb.WorkflowExecutionCompletedEventAttributes{
		Result: jsonPayloads(t, map[string]any{
			"run_id":   "forge-run-t1",
			"status":   "done",
			"cost":     map[string]any{"tokens_in": 11900, "tokens_out": 4750, "rubles": 4.2},
			"base_url": "http://localhost:8095/forge-run-t1/",
		}),
	})
	return b.events
}
