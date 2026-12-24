// Package llm is the provider-agnostic LLM layer: an OpenAI-compatible chat
// interface plus the structured-output pipeline (JSON extraction, schema
// validation, bounded repair loop). See docs/architecture-review.md, R2.
package llm

import "context"

// Role values for chat messages.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// ImageRef points to image bytes for vision messages. DataURI is used for
// small inline images; Path references a file on the run workspace disk.
// Exactly one of them should be set.
type ImageRef struct {
	DataURI string `json:"data_uri,omitempty"`
	Path    string `json:"path,omitempty"`
}

// Message is one chat message. Content may be empty for pure-image messages.
type Message struct {
	Role    string     `json:"role"`
	Content string     `json:"content"`
	Images  []ImageRef `json:"images,omitempty"`
}

// Request is a single chat completion call.
type Request struct {
	Model       string
	Messages    []Message
	JSONMode    bool // ask the provider for JSON output (best effort, not trusted)
	Temperature *float64
	MaxTokens   int
	// StageHint is the pipeline stage name for logging/metrics/tracing.
	StageHint string
}

// Usage reports token counts. Estimated=true when the provider did not
// return usage and the numbers are heuristic (chars/4).
type Usage struct {
	PromptTokens     int  `json:"prompt_tokens"`
	CompletionTokens int  `json:"completion_tokens"`
	Estimated        bool `json:"estimated"`
}

// Response is a chat completion result.
type Response struct {
	Content string
	Model   string
	Usage   Usage
}

// Chat is the single provider interface. Implementations must be safe for
// concurrent use. Retries belong to the Temporal activity layer, not here —
// see docs/architecture-review.md (retry policy is owned by the orchestrator).
type Chat interface {
	Chat(ctx context.Context, req Request) (Response, error)
}
