//go:build live

// Live smoke against a running `go run ./cmd/mockllm` on the default port:
//
//	go run ./cmd/mockllm &
//	go test ./cmd/mockllm -run Live -tags live -v
//
// Skips (not fails) when nothing is listening on 127.0.0.1:8999.
package main

import (
	"context"
	"net"
	"testing"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/llm"
)

func TestLiveMockllmScoreStage(t *testing.T) {
	conn, err := net.Dial("tcp", "127.0.0.1:8999")
	if err != nil {
		t.Skip("mockllm not running on :8999 — start `go run ./cmd/mockllm` first")
	}
	_ = conn.Close()

	c := &llm.OpenAIChat{BaseURL: "http://127.0.0.1:8999/v1"}
	var score domain.ScoreResult
	usage, err := llm.Structured(context.Background(), c, llm.Request{
		Model:    "mock-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "FORGE_STAGE:score\nrate this brief"}},
	}, &score)
	if err != nil {
		t.Fatal(err)
	}
	if score.Score <= 0 || score.Score > 1 || usage.Estimated || usage.PromptTokens == 0 {
		t.Fatalf("live mockllm contract broken: %+v usage=%+v", score, usage)
	}
	t.Logf("live mockllm OK: score=%.2f usage=%+v", score.Score, usage)
}
