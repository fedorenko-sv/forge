package llm

import (
	"context"
	"testing"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// scriptedChat returns pre-scripted replies, consuming one per call.
type scriptedChat struct {
	replies []string
	usage   Usage
	err     error
}

func (s *scriptedChat) Chat(_ context.Context, _ Request) (Response, error) {
	if s.err != nil {
		return Response{}, s.err
	}
	if len(s.replies) == 0 {
		panic("scriptedChat: out of replies")
	}
	r := s.replies[0]
	s.replies = s.replies[1:]
	return Response{Content: r, Usage: s.usage}, nil
}

func TestStructuredHappyPathStripsFences(t *testing.T) {
	chat := &scriptedChat{replies: []string{"```json\n{\"score\":0.5,\"rationale\":\"ok\"}\n```"},
		usage: Usage{PromptTokens: 10, CompletionTokens: 5}}
	var out domain.ScoreResult
	usage, err := Structured(context.Background(), chat, Request{}, &out)
	if err != nil {
		t.Fatal(err)
	}
	if out.Score != 0.5 || out.Rationale != "ok" {
		t.Fatalf("bad decode: %+v", out)
	}
	if usage.PromptTokens != 10 {
		t.Fatalf("bad usage: %+v", usage)
	}
}

func TestStructuredRepairLoopRecovers(t *testing.T) {
	// First reply fails schema validation (score out of range), second is valid.
	chat := &scriptedChat{replies: []string{
		`{"score": 42, "rationale": "oops"}`,
		`{"score": 0.42, "rationale": "fixed"}`,
	}}
	var out domain.ScoreResult
	if _, err := Structured(context.Background(), chat, Request{}, &out); err != nil {
		t.Fatal(err)
	}
	if out.Score != 0.42 {
		t.Fatalf("repair did not land: %+v", out)
	}
	if len(chat.replies) != 0 {
		t.Fatal("repair turn should have consumed the second reply")
	}
}

func TestStructuredGivesUpAfterBound(t *testing.T) {
	bad := `{"score": 42}`
	chat := &scriptedChat{replies: []string{bad, bad, bad, bad}} // 1 + DefaultMaxRepairs
	var out domain.ScoreResult
	if _, err := Structured(context.Background(), chat, Request{}, &out); err == nil {
		t.Fatal("expected error after DefaultMaxRepairs")
	}
}

func TestMockStageFixturesAreSchemaValid(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		trigger string
		target  any
	}{
		{"FORGE_STAGE:score", &domain.ScoreResult{}},
		{"FORGE_STAGE:plan", &domain.PlanResult{}},
		{"FORGE_STAGE:spec", &domain.SpecResult{}},
	} {
		mock := NewStageMock()
		req := Request{Messages: []Message{{Role: RoleUser, Content: tc.trigger + " please"}}}
		// Route through Structured with a tiny wrapper target that implements Validate.
		switch v := tc.target.(type) {
		case *domain.ScoreResult:
			if _, err := Structured(ctx, mock, req, v); err != nil {
				t.Errorf("%s: %v", tc.trigger, err)
			}
		case *domain.PlanResult:
			if _, err := Structured(ctx, mock, req, v); err != nil {
				t.Errorf("%s: %v", tc.trigger, err)
			}
		case *domain.SpecResult:
			if _, err := Structured(ctx, mock, req, v); err != nil {
				t.Errorf("%s: %v", tc.trigger, err)
			}
		}
	}
}
