package report

import (
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	commonpb "go.temporal.io/api/common/v1"
	enumpb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	timestamppb "google.golang.org/protobuf/types/known/timestamppb"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// BuildFromEvents parses a raw history event list into a Report. Pure function
// (no IO, no clock) so the whole parser is covered by the fixture test;
// TemporalBuilder feeds it live history.
//
// EventTime in history is Temporal-server wall clock — the same timeline the
// WP-8 activity interceptor writes into the registry (docs/PLAN.md "Риски
// плана": prefer wall clock over workflow clock for the report; workflow-code
// StageRun rows use workflow time and are not used here).
func BuildFromEvents(runID string, events []*historypb.HistoryEvent) (*Report, error) {
	rep := &Report{
		RunID:       runID,
		Status:      "unknown",
		Media:       map[string]string{},
		GeneratedAt: time.Now().UTC(),
	}
	// One section per ActivityTaskScheduled, in schedule order.
	type state struct {
		sec   StageSection
		ended bool
	}
	var order []*state
	byScheduled := map[int64]*state{}

	// finalize computes derived fields once; sections stay open until a
	// terminal per-stage event or history end (transient activity failures
	// keep the section open for the next attempt — retries share one
	// scheduled id and must collapse into ONE section).
	finalize := func(s *state) {
		if s.ended {
			return
		}
		s.ended = true
		if s.sec.StartedAt != nil && s.sec.CompletedAt != nil {
			base := *s.sec.StartedAt
			if s.sec.LastStartedAt != nil {
				base = *s.sec.LastStartedAt
			}
			s.sec.DurationSeconds = s.sec.CompletedAt.Sub(base).Seconds()
		}
		s.sec.Summary = summarize(s.sec.Stage, s.sec.Output)
		s.sec.Media = mediaFrom(s.sec.Output)
		for _, rel := range s.sec.Media {
			rep.Media[rel] = mediaURL(runID, rel)
		}
		if s.sec.Stage == domain.StageDeploy && s.sec.Output != nil {
			if u, ok := s.sec.Output["base_url"].(string); ok {
				rep.BaseURL = u
			}
		}
	}

	for _, ev := range events {
		switch ev.GetEventType() {
		case enumpb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED:
			if in := payloadJSON(ev.GetWorkflowExecutionStartedEventAttributes().GetInput()); in != nil {
				if m, ok := in.(map[string]any); ok {
					if t, ok := m["task"].(map[string]any); ok {
						rep.TaskID, _ = t["id"].(string)
						rep.Kind, _ = t["kind"].(string)
						rep.Brief, _ = t["brief"].(string)
					}
				}
			}
			rep.Status = string(domain.StatusRunning)

		case enumpb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED:
			a := ev.GetActivityTaskScheduledEventAttributes()
			st := &state{sec: StageSection{
				Stage:       a.GetActivityType().GetName(),
				Status:      "scheduled",
				ScheduledAt: ts(ev.GetEventTime()),
				Input:       asMap(payloadJSON(a.GetInput())),
			}}
			order = append(order, st)
			byScheduled[ev.GetEventId()] = st

		case enumpb.EVENT_TYPE_ACTIVITY_TASK_STARTED:
			a := ev.GetActivityTaskStartedEventAttributes()
			if st := byScheduled[a.GetScheduledEventId()]; st != nil {
				st.sec.Attempts++
				st.sec.Status = "running"
				if st.sec.StartedAt == nil {
					st.sec.StartedAt = ts(ev.GetEventTime())
				}
				st.sec.LastStartedAt = ts(ev.GetEventTime())
			}

		case enumpb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED:
			a := ev.GetActivityTaskCompletedEventAttributes()
			if st := byScheduled[a.GetScheduledEventId()]; st != nil {
				st.sec.Status = "succeeded"
				st.sec.CompletedAt = ts(ev.GetEventTime())
				st.sec.Output = asMap(payloadJSON(a.GetResult()))
				finalize(st)
			}

		case enumpb.EVENT_TYPE_ACTIVITY_TASK_FAILED:
			a := ev.GetActivityTaskFailedEventAttributes()
			if st := byScheduled[a.GetScheduledEventId()]; st != nil {
				// Tentative: a retry attempt may follow; history end or a
				// completion decides whether this failure was terminal.
				st.sec.Status = "failed"
				st.sec.CompletedAt = ts(ev.GetEventTime())
				st.sec.Error = failureMessage(a.GetFailure())
			}

		case enumpb.EVENT_TYPE_ACTIVITY_TASK_TIMED_OUT:
			a := ev.GetActivityTaskTimedOutEventAttributes()
			if st := byScheduled[a.GetScheduledEventId()]; st != nil {
				st.sec.Status = "timed_out"
				st.sec.CompletedAt = ts(ev.GetEventTime())
				st.sec.Error = failureMessage(a.GetFailure())
			}
		}
	}

	// All sections (closed or still open = running/cancelled) in schedule order.
	for _, st := range order {
		finalize(st)
		rep.History = append(rep.History, st.sec)
	}

	// Terminal workflow event → outcome + status.
	for _, ev := range events {
		switch ev.GetEventType() {
		case enumpb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED:
			oc := asMap(payloadJSON(ev.GetWorkflowExecutionCompletedEventAttributes().GetResult()))
			rep.Outcome = oc
			if s, ok := oc["status"].(string); ok && s != "" {
				rep.Status = s
			} else {
				rep.Status = string(domain.StatusDone)
			}
			rep.CostRubles, rep.TokensIn, rep.TokensOut, rep.Estimated = costFrom(oc["cost"])
			if v, ok := oc["auto_regens_used"].(float64); ok {
				rep.AutoRegens = int(v)
			}
			if v, ok := oc["reject_rounds"].(float64); ok {
				rep.RejectRound = int(v)
			}
			if b, ok := oc["base_url"].(string); ok && b != "" {
				rep.BaseURL = b
			}
		case enumpb.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED:
			rep.Status = string(domain.StatusFailed)
			if rep.ErrorNote == "" {
				rep.ErrorNote = failureMessage(ev.GetWorkflowExecutionFailedEventAttributes().GetFailure())
			}
		case enumpb.EVENT_TYPE_WORKFLOW_EXECUTION_CANCELED:
			rep.Status = "cancelled"
		case enumpb.EVENT_TYPE_WORKFLOW_EXECUTION_TIMED_OUT:
			rep.Status = "timed_out"
		}
	}
	return rep, nil
}

// ---- helpers ----------------------------------------------------------------

func ts(t *timestamppb.Timestamp) *time.Time {
	if t == nil {
		return nil
	}
	u := t.AsTime().UTC()
	if u.IsZero() {
		return nil
	}
	return &u
}

// payloadJSON decodes the first payload of a Temporal payload set as JSON
// (the default data converter stores plain JSON bytes; B1 keeps them small).
func payloadJSON(p *commonpb.Payloads) any {
	ps := p.GetPayloads()
	if len(ps) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(ps[0].GetData(), &v); err != nil {
		return nil
	}
	return v
}

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	if v == nil {
		return nil
	}
	return map[string]any{"result": v}
}

func failureMessage(f *failurepb.Failure) string {
	if f == nil {
		return ""
	}
	if f.GetMessage() != "" {
		return f.GetMessage()
	}
	return failureMessage(f.GetCause())
}

// summarize derives a one-line human summary from a stage output, using the
// domain contract fields (summary/rationale/base_url/score/queue id).
func summarize(stage string, out map[string]any) string {
	if out == nil {
		return ""
	}
	if s, ok := out["summary"].(string); ok && s != "" {
		return s
	}
	if v, ok := out["verdict"].(map[string]any); ok {
		if s, ok := v["summary"].(string); ok && s != "" {
			return s
		}
	}
	if s, ok := out["rationale"].(string); ok && s != "" {
		return fmt.Sprintf("score=%v — %s", out["score"], s)
	}
	if s, ok := out["base_url"].(string); ok && s != "" {
		return "deployed at " + s
	}
	if s, ok := out["result"].(string); ok && s != "" {
		return s
	}
	if stage == domain.StageCodegen {
		if a, ok := out["artifact"].(map[string]any); ok {
			if rel, ok := a["rel_path"].(string); ok {
				return "artifact " + rel
			}
		}
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if len(keys) > 0 {
		return strings.Join(keys, ", ")
	}
	return ""
}

// mediaFrom walks a decoded JSON value and collects every domain.FileRef
// shape (object with rel_path). Paths are normalized and traversal-rejected:
// the FileRef contract already requires workspace-relative paths, a bad
// rel_path must never produce a jail-escaping URL.
func mediaFrom(v any) []string {
	seen := map[string]bool{}
	var walk func(any)
	walk = func(n any) {
		switch t := n.(type) {
		case map[string]any:
			if rel, ok := t["rel_path"].(string); ok {
				if clean, ok2 := cleanRel(rel); ok2 && !seen[clean] {
					seen[clean] = true
				}
			}
			for _, child := range t {
				walk(child)
			}
		case []any:
			for _, child := range t {
				walk(child)
			}
		}
	}
	walk(v)
	var out []string
	for rel := range seen {
		out = append(out, rel)
	}
	sort.Strings(out)
	return out
}

// cleanRel normalizes a FileRef rel_path and rejects absolute/traversal paths.
func cleanRel(rel string) (string, bool) {
	rel = strings.ReplaceAll(strings.TrimSpace(rel), "\\", "/")
	if rel == "" || strings.HasPrefix(rel, "/") || len(rel) >= 2 && rel[1] == ':' {
		return "", false
	}
	clean := path.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

// mediaURL is the webui URL serving the file (GET /files/{run_id}/{rel}).
func mediaURL(runID, rel string) string {
	return "/files/" + runID + "/" + rel
}

func costFrom(v any) (rubles float64, in, out int64, est bool) {
	m, ok := v.(map[string]any)
	if !ok {
		return 0, 0, 0, false
	}
	if f, ok := m["rubles"].(float64); ok {
		rubles = f
	}
	if f, ok := m["tokens_in"].(float64); ok {
		in = int64(f)
	}
	if f, ok := m["tokens_out"].(float64); ok {
		out = int64(f)
	}
	est, _ = m["estimated"].(bool)
	return rubles, in, out, est
}
