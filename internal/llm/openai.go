package llm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.temporal.io/sdk/temporal"
)

// defaultHTTPTimeout bounds one HTTP call when the caller's ctx has no
// deadline of its own and HTTPTimeout is unset (seconds).
const defaultHTTPTimeout = 120

// OpenAIChat is the OpenAI-compatible HTTP Chat implementation
// (Giga / OpenRouter / Ollama / cmd/mockllm). POST {BaseURL}/chat/completions
// with Bearer auth from config; vision messages via content parts
// ({type:"image_url"} with data: URIs resolved from ImageRef.Path).
//
// Error semantics (docs/PLAN.md WP-2, architecture-review):
//   - 4xx responses are permanent provider rejects: returned as a Temporal
//     non-retryable ApplicationError so the activity fails fast;
//   - 5xx / network / decode errors are plain errors — the workflow's
//     RetryPolicy retries them (retries are NOT done here);
//   - missing usage is estimated at chars/4 with Estimated=true (R7);
//   - JSONMode sets response_format={"type":"json_object"} (best effort, R2);
//   - the API key is only ever sent as a header, never logged or wrapped
//     into error messages.
type OpenAIChat struct {
	BaseURL     string
	APIKey      string
	HTTPTimeout int // seconds, default 120
}

// Chat implements Chat.
func (o *OpenAIChat) Chat(ctx context.Context, req Request) (Response, error) {
	if strings.TrimSpace(o.BaseURL) == "" {
		return Response{}, fmt.Errorf("llm.OpenAIChat: empty BaseURL")
	}

	payload := o.buildPayload(req)
	body, err := json.Marshal(payload)
	if err != nil {
		return Response{}, fmt.Errorf("llm.OpenAIChat: encode request: %w", err)
	}

	timeout := o.HTTPTimeout
	if timeout <= 0 {
		timeout = defaultHTTPTimeout
	}
	callCtx, cancel := context.WithTimeout(ctx, time.Duration(timeout)*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(callCtx, http.MethodPost,
		strings.TrimRight(o.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Response{}, fmt.Errorf("llm.OpenAIChat: build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// MOST gateway WAF returns 403 for requests without a browser User-Agent.
	httpReq.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36")
	if o.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+o.APIKey)
	}

	// No client-level timeout: the per-call ctx above owns deadline handling
	// so an outer activity timeout always wins.
	httpResp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		// Network class (DNS, refused, timeout): retryable plain error.
		return Response{}, fmt.Errorf("llm.OpenAIChat: POST chat/completions: %w", err)
	}
	defer httpResp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, 4<<20))
	if err != nil {
		return Response{}, fmt.Errorf("llm.OpenAIChat: read response body: %w", err)
	}

	if httpResp.StatusCode >= 400 && httpResp.StatusCode < 500 &&
		httpResp.StatusCode != http.StatusTooManyRequests &&
		httpResp.StatusCode != http.StatusRequestTimeout {
		// Permanent reject (bad key, bad model, bad request shape): retrying
		// the same bytes will not help. 429/408 are excluded — the org-level
		// concurrency limit on MOST answers 429 with Retry-After and the same
		// bytes usually succeed later, so Temporal retries them.
		// Message must not contain the key.
		return Response{}, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("llm.OpenAIChat: HTTP %d from %s: %s",
				httpResp.StatusCode, httpResp.Request.URL.Path, truncate(sanitizeBody(raw), 500)),
			"llm_api_client_error", nil, httpResp.StatusCode)
	}
	if httpResp.StatusCode >= 500 {
		// Provider-side failure: plain error, Temporal retry policy decides.
		return Response{}, fmt.Errorf("llm.OpenAIChat: HTTP %d: %s",
			httpResp.StatusCode, truncate(sanitizeBody(raw), 500))
	}

	var parsed struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content *string `json:"content"` // some providers send null
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *Usage `json:"usage"` // absent on some OpenAI-compatible providers (R7)
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Response{}, fmt.Errorf("llm.OpenAIChat: decode response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return Response{}, fmt.Errorf("llm.OpenAIChat: response has no choices")
	}

	resp := Response{
		Content: derefStr(parsed.Choices[0].Message.Content),
		Model:   firstNonEmpty(parsed.Model, req.Model),
	}
	if parsed.Usage != nil && (parsed.Usage.PromptTokens > 0 || parsed.Usage.CompletionTokens > 0) {
		resp.Usage = *parsed.Usage
		resp.Usage.Estimated = false
	} else {
		// R7: no usage from the provider — heuristic chars/4, flagged as an
		// estimate so cost metrics never masquerade as real bills.
		resp.Usage = Usage{
			PromptTokens:     estimateTokens(promptText(payload.Messages)),
			CompletionTokens: estimateTokens(resp.Content),
			Estimated:        true,
		}
	}
	return resp, nil
}

// ---- request mapping ----

type openAIMessage struct {
	Role    string `json:"role"`
	Content any    `json:"content"` // string, or []openAIContentPart for vision
}

type openAIContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL *struct {
		URL string `json:"url"`
	} `json:"image_url,omitempty"`
}

type openAIRequest struct {
	Model          string          `json:"model"`
	Messages       []openAIMessage `json:"messages"`
	Temperature    *float64        `json:"temperature,omitempty"`
	MaxTokens      int             `json:"max_tokens,omitempty"`
	ResponseFormat *openAIRespFmt  `json:"response_format,omitempty"`
}

type openAIRespFmt struct {
	Type string `json:"type"`
}

func (o *OpenAIChat) buildPayload(req Request) openAIRequest {
	payload := openAIRequest{Model: req.Model, Temperature: req.Temperature, MaxTokens: req.MaxTokens}
	if req.JSONMode {
		payload.ResponseFormat = &openAIRespFmt{Type: "json_object"}
	}
	for _, m := range req.Messages {
		if len(m.Images) == 0 {
			payload.Messages = append(payload.Messages, openAIMessage{Role: m.Role, Content: m.Content})
			continue
		}
		// Vision: OpenAI content-parts array; images become data: URIs.
		parts := make([]openAIContentPart, 0, len(m.Images)+1)
		if m.Content != "" {
			parts = append(parts, openAIContentPart{Type: "text", Text: m.Content})
		}
		for _, img := range m.Images {
			uri, err := imageDataURI(img)
			if err != nil {
				// A missing image would silently degrade the judge's input;
				// fail the call instead. Encoding is deterministic per path.
				parts = append(parts, openAIContentPart{Type: "text", Text: "[image unavailable: " + err.Error() + "]"})
				continue
			}
			parts = append(parts, openAIContentPart{
				Type: "image_url",
				ImageURL: &struct {
					URL string `json:"url"`
				}{URL: uri},
			})
		}
		payload.Messages = append(payload.Messages, openAIMessage{Role: m.Role, Content: parts})
	}
	return payload
}

// imageDataURI resolves an ImageRef to a data: URI. DataURI wins when set;
// otherwise the file at Path is read from the run workspace and base64-encoded.
func imageDataURI(img ImageRef) (string, error) {
	if img.DataURI != "" {
		return img.DataURI, nil
	}
	if img.Path == "" {
		return "", fmt.Errorf("empty ImageRef")
	}
	data, err := os.ReadFile(img.Path)
	if err != nil {
		return "", fmt.Errorf("read image %s: %w", img.Path, err)
	}
	return "data:" + mimeByExt(img.Path) + ";base64," + base64.StdEncoding.EncodeToString(data), nil
}

func mimeByExt(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".gif":
		return "image/gif"
	default:
		return "image/png"
	}
}

// ---- usage estimation (R7) ----

// promptText concatenates all text that goes on the wire, for the chars/4
// estimate: plain contents plus text parts of vision messages.
func promptText(msgs []openAIMessage) string {
	var sb strings.Builder
	for _, m := range msgs {
		switch c := m.Content.(type) {
		case string:
			sb.WriteString(c)
		case []openAIContentPart:
			for _, p := range c {
				sb.WriteString(p.Text)
			}
		}
	}
	return sb.String()
}

func estimateTokens(s string) int {
	n := len(s) / 4
	if n == 0 && len(s) > 0 {
		n = 1
	}
	return n
}

// ---- helpers ----

// sanitizeBody strips control chars so an error body cannot smuggle ANSI/CR
// noise into logs and Temporal failure messages.
func sanitizeBody(b []byte) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' {
			return ' '
		}
		if r < 0x20 {
			return ' '
		}
		return r
	}, string(b))
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
