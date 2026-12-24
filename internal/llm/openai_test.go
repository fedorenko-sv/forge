package llm

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/temporal"
)

// completionResp builds an OpenAI chat-completion reply body.
func completionResp(content string, usage map[string]any) map[string]any {
	out := map[string]any{
		"id":      "test-1",
		"object":  "chat.completion",
		"created": 1,
		"model":   "answered-model",
		"choices": []any{map[string]any{
			"index": 0,
			"message": map[string]any{
				"role":    "assistant",
				"content": content,
			},
			"finish_reason": "stop",
		}},
	}
	if usage != nil {
		out["usage"] = usage
	}
	return out
}

func TestOpenAIChatHappyPath(t *testing.T) {
	var sawAuth, sawPath string
	var sawBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		sawPath = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sawBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(completionResp("hello back", map[string]any{
			"prompt_tokens": 11, "completion_tokens": 3, "total_tokens": 14,
		}))
	}))
	defer srv.Close()

	c := &OpenAIChat{BaseURL: srv.URL + "/v1", APIKey: "sk-test-123"}
	resp, err := c.Chat(context.Background(), Request{
		Model:    "giga-pro",
		Messages: []Message{{Role: RoleUser, Content: "ping"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "hello back" || resp.Model != "answered-model" {
		t.Fatalf("bad response: %+v", resp)
	}
	if resp.Usage.PromptTokens != 11 || resp.Usage.CompletionTokens != 3 || resp.Usage.Estimated {
		t.Fatalf("bad usage mapping: %+v", resp.Usage)
	}
	if sawAuth != "Bearer sk-test-123" {
		t.Fatalf("bad auth header: %q", sawAuth)
	}
	if sawPath != "/v1/chat/completions" {
		t.Fatalf("bad path: %q", sawPath)
	}
	if sawBody["model"] != "giga-pro" {
		t.Fatalf("bad model in body: %v", sawBody["model"])
	}
	if _, ok := sawBody["response_format"]; ok {
		t.Fatalf("response_format must be absent without JSONMode: %v", sawBody["response_format"])
	}
	// String content stays a plain string for non-vision messages.
	msgs := sawBody["messages"].([]any)
	if got := msgs[0].(map[string]any)["content"]; got != "ping" {
		t.Fatalf("content should stay a string, got %#v", got)
	}
}

func TestOpenAIChatJSONModeSetsResponseFormat(t *testing.T) {
	var sawBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sawBody)
		_ = json.NewEncoder(w).Encode(completionResp(`{"ok":true}`, nil))
	}))
	defer srv.Close()

	c := &OpenAIChat{BaseURL: srv.URL}
	temp := 0.2
	_, err := c.Chat(context.Background(), Request{
		Model:       "m",
		Messages:    []Message{{Role: RoleUser, Content: "x"}},
		JSONMode:    true,
		Temperature: &temp,
		MaxTokens:   512,
	})
	if err != nil {
		t.Fatal(err)
	}
	rf, ok := sawBody["response_format"].(map[string]any)
	if !ok || rf["type"] != "json_object" {
		t.Fatalf("response_format missing/wrong: %v", sawBody["response_format"])
	}
	if sawBody["max_tokens"].(float64) != 512 || sawBody["temperature"].(float64) != 0.2 {
		t.Fatalf("params not forwarded: %v", sawBody)
	}
}

func TestOpenAIChatMissingUsageEstimated(t *testing.T) {
	// R7: provider omits usage -> chars/4 heuristic with Estimated=true.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(completionResp(strings.Repeat("a", 400), nil))
	}))
	defer srv.Close()

	c := &OpenAIChat{BaseURL: srv.URL}
	prompt := strings.Repeat("p", 88) // 88/4 = 22
	resp, err := c.Chat(context.Background(), Request{
		Model:    "m",
		Messages: []Message{{Role: RoleUser, Content: prompt}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Usage.Estimated {
		t.Fatal("usage must be flagged Estimated when provider omits it")
	}
	if resp.Usage.CompletionTokens != 100 { // 400/4
		t.Fatalf("completion estimate = %d, want 100", resp.Usage.CompletionTokens)
	}
	if resp.Usage.PromptTokens != 22 { // 88/4
		t.Fatalf("prompt estimate = %d, want 22", resp.Usage.PromptTokens)
	}
}

func TestOpenAIChatZeroUsageTreatedAsMissing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(completionResp("short", map[string]any{
			"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0,
		}))
	}))
	defer srv.Close()

	c := &OpenAIChat{BaseURL: srv.URL}
	resp, err := c.Chat(context.Background(), Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "hi"}}})
	if err != nil {
		t.Fatal(err)
	}
	if !resp.Usage.Estimated {
		t.Fatalf("all-zero usage should fall back to estimate, got %+v", resp.Usage)
	}
}

func TestOpenAIChat4xxIsNonRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":{"message":"Incorrect API key provided"}}`, http.StatusUnauthorized)
	}))
	defer srv.Close()

	c := &OpenAIChat{BaseURL: srv.URL, APIKey: "sk-bad"}
	_, err := c.Chat(context.Background(), Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err == nil {
		t.Fatal("expected error on 401")
	}
	var ae *temporal.ApplicationError
	if !errors.As(err, &ae) {
		t.Fatalf("4xx error must be a Temporal ApplicationError, got %T: %v", err, err)
	}
	if !ae.NonRetryable() {
		t.Fatal("4xx ApplicationError must be NonRetryable")
	}
	if ae.Type() != "llm_api_client_error" {
		t.Fatalf("bad app error type: %q", ae.Type())
	}
	if strings.Contains(err.Error(), "sk-bad") {
		t.Fatal("API key leaked into error message")
	}
}

func TestOpenAIChat5xxIsRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream exploded", http.StatusBadGateway)
	}))
	defer srv.Close()

	c := &OpenAIChat{BaseURL: srv.URL}
	_, err := c.Chat(context.Background(), Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err == nil {
		t.Fatal("expected error on 502")
	}
	var ae *temporal.ApplicationError
	if errors.As(err, &ae) {
		t.Fatalf("5xx must stay a plain retryable error, got ApplicationError: %v", err)
	}
	if !strings.Contains(err.Error(), "502") {
		t.Fatalf("status should be in message: %v", err)
	}
}

func TestOpenAIChatNetworkErrorRetryable(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	addr := srv.URL
	srv.Close() // port now refuses connections

	c := &OpenAIChat{BaseURL: addr}
	_, err := c.Chat(context.Background(), Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err == nil {
		t.Fatal("expected network error")
	}
	var ae *temporal.ApplicationError
	if errors.As(err, &ae) {
		t.Fatalf("network errors must stay retryable plain errors, got %T", err)
	}
}

func TestOpenAIChatContextDeadline(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer func() { close(release); srv.Close() }()

	c := &OpenAIChat{BaseURL: srv.URL, HTTPTimeout: 30} // long client timeout
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := c.Chat(ctx, Request{Model: "m", Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err == nil {
		t.Fatal("expected deadline error from caller ctx")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("caller ctx must win; got %v", err)
	}
}

// 1x1 transparent PNG.
var png1x1 = []byte{
	0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, 0x00, 0x00, 0x00, 0x0D,
	0x49, 0x48, 0x44, 0x52, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01,
	0x08, 0x06, 0x00, 0x00, 0x00, 0x1F, 0x15, 0xC4, 0x89, 0x00, 0x00, 0x00,
	0x0A, 0x49, 0x44, 0x41, 0x54, 0x78, 0x9C, 0x63, 0x00, 0x01, 0x00, 0x00,
	0x05, 0x00, 0x01, 0x0D, 0x0A, 0x2D, 0xB4, 0x00, 0x00, 0x00, 0x00, 0x49,
	0x45, 0x4E, 0x44, 0xAE, 0x42, 0x60, 0x82,
}

func TestOpenAIChatVisionContentParts(t *testing.T) {
	dir := t.TempDir()
	imgPath := filepath.Join(dir, "shot.png")
	if err := os.WriteFile(imgPath, png1x1, 0o644); err != nil {
		t.Fatal(err)
	}
	const inlineURI = "data:image/png;base64,AAAA"

	var sawBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sawBody)
		_ = json.NewEncoder(w).Encode(completionResp(`{"pass":true}`, nil))
	}))
	defer srv.Close()

	c := &OpenAIChat{BaseURL: srv.URL}
	_, err := c.Chat(context.Background(), Request{
		Model: "vision-model",
		Messages: []Message{
			{Role: RoleSystem, Content: "you are a judge"},
			{Role: RoleUser, Content: "FORGE_STAGE:judge check this screenshot",
				Images: []ImageRef{{Path: imgPath}, {DataURI: inlineURI}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	msgs := sawBody["messages"].([]any)
	sysContent := msgs[0].(map[string]any)["content"]
	if sysContent != "you are a judge" {
		t.Fatalf("text-only message must stay a string, got %#v", sysContent)
	}
	parts, ok := msgs[1].(map[string]any)["content"].([]any)
	if !ok {
		t.Fatalf("vision message content must be a parts array, got %#v", msgs[1])
	}
	if len(parts) != 3 {
		t.Fatalf("want 1 text + 2 image parts, got %d: %#v", len(parts), parts)
	}
	if parts[0].(map[string]any)["type"] != "text" {
		t.Fatalf("first part should be text: %#v", parts[0])
	}
	// File-backed image: resolved to a data: URI with base64 of the file bytes.
	img0 := parts[1].(map[string]any)
	if img0["type"] != "image_url" {
		t.Fatalf("part 1 should be image_url: %#v", img0)
	}
	url0 := img0["image_url"].(map[string]any)["url"].(string)
	if !strings.HasPrefix(url0, "data:image/png;base64,") {
		t.Fatalf("bad data URI for file image: %s", url0[:min(len(url0), 60)])
	}
	// The base64 payload must decode back to the exact file bytes.
	b64 := strings.TrimPrefix(url0, "data:image/png;base64,")
	decoded, derr := base64.StdEncoding.DecodeString(b64)
	if derr != nil || string(decoded) != string(png1x1) {
		t.Fatalf("data URI payload does not round-trip file bytes: %v", derr)
	}
	// Inline DataURI passes through untouched.
	url1 := parts[2].(map[string]any)["image_url"].(map[string]any)["url"].(string)
	if url1 != inlineURI {
		t.Fatalf("inline DataURI must pass through, got %q", url1)
	}
}

func TestOpenAIChatVisionMissingFileDegradesToTextNote(t *testing.T) {
	var sawBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &sawBody)
		_ = json.NewEncoder(w).Encode(completionResp("ok", nil))
	}))
	defer srv.Close()

	c := &OpenAIChat{BaseURL: srv.URL}
	_, err := c.Chat(context.Background(), Request{
		Model: "m",
		Messages: []Message{{Role: RoleUser, Content: "look",
			Images: []ImageRef{{Path: filepath.Join(t.TempDir(), "missing.png")}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	blob, _ := json.Marshal(sawBody)
	if !strings.Contains(string(blob), "[image unavailable:") {
		t.Fatalf("missing file should degrade to an explicit text note, got %s", blob)
	}
}
