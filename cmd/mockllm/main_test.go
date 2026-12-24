package main

import (
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/llm"
)

// startMock boots the real mockllm HTTP handler on a local port — these tests
// exercise the full wire path: OpenAIChat -> HTTP -> stage-mock dispatch.
func startMock(t *testing.T, badFirstN int) *httptest.Server {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := httptest.NewServer(newServer(log, llm.NewStageMock(), badFirstN))
	t.Cleanup(srv.Close)
	return srv
}

func chat(t *testing.T, srv *httptest.Server) *llm.OpenAIChat {
	t.Helper()
	return &llm.OpenAIChat{BaseURL: srv.URL + "/v1", APIKey: "sk-mock"}
}

func TestStageMarkersOverTheWire(t *testing.T) {
	srv := startMock(t, 0)
	c := chat(t, srv)
	ctx := context.Background()

	var score domain.ScoreResult
	if _, err := llm.Structured(ctx, c, llm.Request{Model: "mock-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "FORGE_STAGE:score\nrate this brief"}}}, &score); err != nil {
		t.Fatal(err)
	}
	if score.Score <= 0 || score.Score > 1 {
		t.Fatalf("score stage broken: %+v", score)
	}

	var plan domain.PlanResult
	if _, err := llm.Structured(ctx, c, llm.Request{Model: "mock-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "FORGE_STAGE:plan\nmake a plan"}}}, &plan); err != nil {
		t.Fatal(err)
	}
	if len(plan.Stages) == 0 || len(plan.Criteria) == 0 {
		t.Fatalf("plan stage broken: %+v", plan)
	}
}

func TestVisionJudgeOverTheWire(t *testing.T) {
	dir := t.TempDir()
	img := filepath.Join(dir, "shot.png")
	// Any bytes work: mockllm only flattens text parts.
	if err := os.WriteFile(img, []byte("fake-png-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := startMock(t, 0)

	var verdict domain.QAVerdict
	_, err := llm.Structured(context.Background(), chat(t, srv), llm.Request{
		Model: "mock-model-vision",
		Messages: []llm.Message{{
			Role:    llm.RoleUser,
			Content: "FORGE_STAGE:judge\ncriteria c1,c2 — verify the screenshots",
			Images:  []llm.ImageRef{{Path: img}, {DataURI: "data:image/png;base64,AAAA"}},
		}},
	}, &verdict)
	if err != nil {
		t.Fatal(err)
	}
	if !verdict.Pass || len(verdict.Checks) != 2 {
		t.Fatalf("judge stage broken over vision path: %+v", verdict)
	}
}

// MOCKLLM_BAD_SCHEMA=N: the first N answers are schema-broken; llm.Structured's
// repair loop must chew through them and still land on the canned valid JSON.
func TestBadSchemaFlagDrivesRepairLoop(t *testing.T) {
	const badN = 2
	srv := startMock(t, badN)

	var score domain.ScoreResult
	usage, err := llm.Structured(context.Background(), chat(t, srv), llm.Request{
		Model:    "mock-model",
		Messages: []llm.Message{{Role: llm.RoleUser, Content: "FORGE_STAGE:score\nrate this brief"}},
	}, &score)
	if err != nil {
		t.Fatalf("repair loop did not recover with badFirstN=%d: %v", badN, err)
	}
	if score.Score <= 0 || score.Score > 1 {
		t.Fatalf("final score broken: %+v", score)
	}
	if usage.Estimated {
		t.Fatalf("mockllm always sends usage; got %+v", usage)
	}
}

func TestHealthz(t *testing.T) {
	srv := startMock(t, 0)
	resp, err := srv.Client().Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("healthz broken: %d %q", resp.StatusCode, body)
	}
}
