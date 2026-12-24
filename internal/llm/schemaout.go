package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// DefaultMaxRepairs bounds the schema-repair loop (design: bounded retries
// on structured output before the stage escalates).
const DefaultMaxRepairs = 3

// Structured calls the model, extracts a JSON object from the reply, unmarshals
// it into out and runs out.Validate(). On schema failure it runs a bounded
// repair loop: the model gets the schema, its broken reply and the validation
// error, and is asked to emit only valid JSON. If all attempts fail, an error
// is returned and the stage fails via Temporal retry policy.
//
// Validation is ours (Go types + Validator), the provider's JSON mode is only
// a hint — see architecture-review R2.
func Structured[T any](ctx context.Context, chat Chat, req Request, out *T) (Usage, error) {
	req.JSONMode = true
	resp, err := chat.Chat(ctx, req)
	if err != nil {
		return Usage{}, fmt.Errorf("llm.Structured: chat call: %w", err)
	}
	usage := resp.Usage

	messages := append([]Message(nil), req.Messages...)
	lastErr := error(nil)

	for attempt := 0; ; attempt++ {
		raw := extractJSON(resp.Content)
		// Permissive unmarshal on purpose: providers may add fields; our
		// contract is enforced by the Validator, not by strict decoding.
		if uerr := json.Unmarshal([]byte(raw), out); uerr != nil {
			lastErr = fmt.Errorf("json decode: %w", uerr)
		} else if verr := validate(out); verr != nil {
			lastErr = verr
		} else {
			return usage, nil
		}
		if attempt >= DefaultMaxRepairs {
			return usage, fmt.Errorf("llm.Structured: schema still invalid after %d repairs: %w", attempt, lastErr)
		}
		// Repair turn: model sees its broken output and the concrete error.
		messages = append(messages,
			Message{Role: RoleAssistant, Content: resp.Content},
			Message{Role: RoleUser, Content: repairPrompt(out, lastErr)},
		)
		req.Messages = messages
		resp, err = chat.Chat(ctx, req)
		if err != nil {
			return usage, fmt.Errorf("llm.Structured: repair call: %w", err)
		}
		usage.PromptTokens += resp.Usage.PromptTokens
		usage.CompletionTokens += resp.Usage.CompletionTokens
		usage.Estimated = usage.Estimated || resp.Usage.Estimated
	}
}

// validate runs the domain Validator if *out implements it.
func validate(v any) error {
	type validator interface{ Validate() error }
	if vv, ok := v.(validator); ok {
		return vv.Validate()
	}
	return nil
}

func repairPrompt(schemaHint any, lastErr error) string {
	schema, err := json.MarshalIndent(schemaHint, "", "  ")
	if err != nil {
		schema = []byte("{}")
	}
	return fmt.Sprintf(
		"Your previous reply failed our schema validation with error: %v.\n"+
			"Respond again with ONLY a valid JSON object matching this shape (no prose, no markdown fences):\n%s",
		lastErr, truncate(string(schema), 4000))
}

// extractJSON strips markdown fences and grabs the outermost JSON object.
func extractJSON(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "```json")
	s = strings.TrimPrefix(s, "```")
	s = strings.TrimSuffix(s, "```")
	s = strings.TrimSpace(s)
	start := strings.IndexByte(s, '{')
	end := strings.LastIndexByte(s, '}')
	if start >= 0 && end > start {
		return s[start : end+1]
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…(truncated)"
}
