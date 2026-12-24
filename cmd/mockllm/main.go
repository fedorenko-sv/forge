// Command mockllm is a tiny offline OpenAI-compatible chat-completions server
// for development and CI: it answers with valid canned JSON for every Forge
// structured stage (dispatch on the "FORGE_STAGE:<name>" prompt marker).
// Point LLM_BASE_URL at http://localhost:8999/v1 and the whole pipeline runs
// with zero API spend (design constraint: local mock LLM must keep everything
// runnable).
//
// WP-2 may extend fixtures/behavior but must keep the stage-marker contract
// (WP-3/WP-6 tests depend on it).
//
// Env flags:
//   - MOCKLLM_ADDR          listen address, default ":8999"
//   - MOCKLLM_BAD_SCHEMA=N  the first N chat-completions requests answer with
//     schema-broken content (valid HTTP 200, not JSON), forcing the
//     llm.Structured repair loop in a live run; from request N+1 the server is
//     healthy again. Stage-marker dispatch is unchanged.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/fedorenko-sv/forge/internal/llm"
)

func main() {
	addr := os.Getenv("MOCKLLM_ADDR")
	if addr == "" {
		addr = ":8999"
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	badN := 0
	if v := os.Getenv("MOCKLLM_BAD_SCHEMA"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			log.Error("mockllm: bad MOCKLLM_BAD_SCHEMA value", "value", v)
			os.Exit(1)
		}
		badN = n
	}

	srv := newServer(log, llm.NewStageMock(), badN)
	log.Info("forge mockllm listening", "addr", addr,
		"bad_schema_first_n", badN,
		"hint", "set LLM_BASE_URL=http://localhost:8999/v1")
	if err := http.ListenAndServe(addr, srv); err != nil {
		log.Error("mockllm", "err", err)
		os.Exit(1)
	}
}

// badGate hands out the first N "broken schema" answers, thread-safely.
type badGate struct {
	mu        sync.Mutex
	remaining int
}

func (g *badGate) take() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.remaining <= 0 {
		return false
	}
	g.remaining--
	return true
}

// newServer builds the mockllm HTTP handler. mock is the stage-marker canned
// responder; badFirstN forces schema-broken replies for that many requests.
func newServer(log *slog.Logger, mock *llm.MockChat, badFirstN int) http.Handler {
	gate := &badGate{remaining: badFirstN}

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
		var stage string
		for _, m := range body.Messages {
			text := flattenContent(m.Content)
			req.Messages = append(req.Messages, llm.Message{Role: m.Role, Content: text})
			if s := stageOf(text); s != "" {
				stage = s
			}
		}

		content := ""
		usage := llm.Usage{PromptTokens: 100, CompletionTokens: 50}
		if gate.take() {
			// Repair-cycle exercise: HTTP 200 + prose, so llm.Structured's
			// JSON extraction/validation fails and the repair loop kicks in.
			content = "Sorry, I could not format the answer as JSON this time."
			usage = llm.Usage{PromptTokens: 40, CompletionTokens: 12}
			log.Info("mockllm: forced bad-schema reply", "stage", stage, "remaining", gate.remaining)
		} else {
			resp, err := mock.Chat(context.Background(), req)
			if err != nil {
				log.Warn("mockllm: no canned match", "err", err)
				http.Error(w, `{"error":{"message":"no canned response for prompt"}}`, http.StatusUnprocessableEntity)
				return
			}
			content = resp.Content
			usage = resp.Usage
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":      fmt.Sprintf("mock-%d", time.Now().UnixMilli()),
			"object":  "chat.completion",
			"created": time.Now().Unix(),
			"model":   body.Model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]any{"role": "assistant", "content": content},
				"finish_reason": "stop",
			}},
			"usage": map[string]int{
				"prompt_tokens":     usage.PromptTokens,
				"completion_tokens": usage.CompletionTokens,
				"total_tokens":      usage.PromptTokens + usage.CompletionTokens,
			},
		})
	})
	return mux
}

// stageOf extracts the FORGE_STAGE:<name> marker for logging; the dispatch
// itself stays in llm.MockChat trigger matching (frozen contract).
func stageOf(text string) string {
	const marker = "FORGE_STAGE:"
	i := strings.Index(text, marker)
	if i < 0 {
		return ""
	}
	rest := text[i+len(marker):]
	end := len(rest)
	for j, r := range rest {
		if r == '\n' || r == ' ' || r == '\r' {
			end = j
			break
		}
	}
	return rest[:end]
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
