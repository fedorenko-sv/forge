package llm

import (
	"context"
	"errors"
)

// ErrNotImplemented marks replacement points for work packages.
// Builders: implement the WP assigned to this file, delete the panic.
var ErrNotImplemented = errors.New("forge: not implemented yet (see docs/PLAN.md)")

// OpenAIChat is the OpenAI-compatible HTTP Chat implementation
// (Giga / OpenRouter / Ollama / cmd/mockllm). POST {BaseURL}/chat/completions
// with Bearer auth from config; vision messages via content parts
// ({type:"image_url"} with data: URIs resolved from ImageRef.Path).
//
// WP-2 implements this. Requirements (docs/PLAN.md WP-2):
//   - timeout ctx-aware HTTP client; retries are NOT done here (Temporal owns them);
//   - usage mapping: missing usage => heuristic chars/4 with Estimated=true (R7);
//   - JSONMode => body "response_format": {"type":"json_object"} (best effort);
//   - API key only from config; never logged.
type OpenAIChat struct {
	BaseURL     string
	APIKey      string
	HTTPTimeout int // seconds, default 120
}

// Chat implements Chat.
func (o *OpenAIChat) Chat(_ context.Context, _ Request) (Response, error) {
	panic("WP-2 implements OpenAIChat.Chat — see docs/PLAN.md")
}
