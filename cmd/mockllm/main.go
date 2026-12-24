// Command mockllm is a tiny offline OpenAI-compatible chat-completions server
// for development and CI: it answers with valid canned JSON for every Forge
// structured stage (dispatch on the "FORGE_STAGE:<name>" prompt marker).
// Point LLM_BASE_URL at http://localhost:8999/v1 and the whole pipeline runs
// with zero API spend (design constraint: local mock LLM must keep everything
// runnable).
//
// WP-2 may extend fixtures/behavior but must keep the stage-marker contract
// (WP-3/WP-6 tests depend on it).
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/fedorenko-sv/forge/internal/llm"
)

func main() {
	addr := os.Getenv("MOCKLLM_ADDR")
	if addr == "" {
		addr = ":8999"
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	mock := llm.NewStageMock()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("POST /v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"` // string or content-parts array
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, `{"error":{"message":"bad json"}}`, http.StatusBadRequest)
			return
		}
		req := llm.Request{Model: body.Model}
		for _, m := range body.Messages {
			req.Messages = append(req.Messages, llm.Message{Role: m.Role, Content: flattenContent(m.Content)})
		}
		resp, err := mock.Chat(context.Background(), req)
		if err != nil {
			log.Warn("mockllm: no canned match", "err", err)
			http.Error(w, `{"error":{"message":"no canned response for prompt"}}`, http.StatusUnprocessableEntity)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      fmt.Sprintf("mock-%d", time.Now().UnixMilli()),
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   resp.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": resp.Content},
				"finish_reason": "stop",
			}},
			"usage": map[string]int{
				"prompt_tokens":     resp.Usage.PromptTokens,
				"completion_tokens": resp.Usage.CompletionTokens,
				"total_tokens":      resp.Usage.PromptTokens + resp.Usage.CompletionTokens,
			},
		})
	})

	log.Info("forge mockllm listening", "addr", addr, "hint", "set LLM_BASE_URL=http://localhost:8999/v1")
	if err := http.ListenAndServe(addr, mux); err != nil {
		log.Error("mockllm", "err", err)
		os.Exit(1)
	}
}

// flattenContent accepts plain string content or OpenAI content-parts arrays
// (vision messages) and concatenates all text parts for trigger matching.
func flattenContent(c any) string {
	switch v := c.(type) {
	case string:
		return v
	case []any:
		out := ""
		for _, part := range v {
			if p, ok := part.(map[string]any); ok {
				if s, ok := p["text"].(string); ok {
					out += s + "\n"
				}
			}
		}
		return out
	default:
		return ""
	}
}
