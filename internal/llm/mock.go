package llm

import (
	"context"
	"strings"
	"sync"
)

// MockChat is an in-process Chat for tests and offline development. It replies
// with the first canned response whose Trigger substring appears in the joined
// messages; responses may be mutated by tests between calls.
type MockChat struct {
	mu     sync.Mutex
	Canned []CannedResponse
	// Calls records every request for assertions.
	Calls []Request
}

// CannedResponse maps a prompt trigger to a reply. If Reply is not valid JSON,
// llm.Structured will enter its repair loop — useful for testing that loop.
type CannedResponse struct {
	Trigger string // substring matched against prompt text
	Reply   string
	Usage   Usage
}

// NewStageMock returns a MockChat preloaded with valid canned JSON for every
// Forge structured stage (triggers are the STAGE markers in prompt text).
func NewStageMock() *MockChat {
	return &MockChat{Canned: []CannedResponse{
		{Trigger: "FORGE_STAGE:score", Reply: `{"score":0.82,"red_flags":[],"rationale":"clear scope, fair budget, fixed deadline"}`,
			Usage: Usage{PromptTokens: 300, CompletionTokens: 90}},
		{Trigger: "FORGE_STAGE:plan", Reply: `{"stages":[{"name":"hero","goal":"hero block with name, tagline, hours"},{"name":"menu","goal":"3 signature drinks"},{"name":"contact","goal":"address + working feedback form"}],"criteria":[{"id":"c1","text":"Page renders with hero, menu and contact sections","mandatory":true},{"id":"c2","text":"Feedback form shows a thank-you state on submit","mandatory":true}],"assumptions":["single page, RU copy"]}`,
			Usage: Usage{PromptTokens: 500, CompletionTokens: 220}},
		{Trigger: "FORGE_STAGE:spec", Reply: `{"summary":"One-page landing for cafe 'Par'","sections":[{"title":"Hero","body":"Name, tagline, opening hours, address"},{"title":"Menu","body":"Three signature drinks with prices"},{"title":"Contact","body":"Address, map placeholder, feedback form (name, phone, submit -> thank-you)"}]}`,
			Usage: Usage{PromptTokens: 600, CompletionTokens: 260}},
		{Trigger: "FORGE_STAGE:judge", Reply: `{"pass":true,"summary":"all mandatory criteria hold","checks":[{"id":"c1","criterion_id":"c1","pass":true,"note":"hero, menu, contact rendered"},{"id":"c2","criterion_id":"c2","pass":true,"note":"form shows thank-you state"}]}`,
			Usage: Usage{PromptTokens: 1500, CompletionTokens: 180}},
	}}
}

// Chat implements Chat.
func (m *MockChat) Chat(_ context.Context, req Request) (Response, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.Calls = append(m.Calls, req)

	blob := make([]string, 0, len(req.Messages))
	for _, msg := range req.Messages {
		blob = append(blob, msg.Content)
	}
	joined := strings.Join(blob, "\n")
	for _, c := range m.Canned {
		if c.Trigger != "" && strings.Contains(joined, c.Trigger) {
			return Response{Content: c.Reply, Model: req.Model, Usage: c.Usage}, nil
		}
	}
	return Response{}, errNoCanned{joined: firstN(joined, 120)}
}

type errNoCanned struct{ joined string }

func (e errNoCanned) Error() string {
	return "llm.MockChat: no canned response matches prompt: " + e.joined
}

// Ensure MockChat is JSON-friendly for test fixture generation.

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
