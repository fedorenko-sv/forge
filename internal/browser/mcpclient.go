package browser

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// ---------------------------------------------------------------------------
// MCPClient — the QA-side (WP-6) implementation of the frozen Client contract
// on top of the MCP streamable-HTTP transport exposed by cmd/mcpbrowser
// (WP-4, default http://localhost:9101/).
//
// Stdlib JSON-RPC on purpose: go-sdk v1.9.1 ships the streamable transport
// server-side only (docs/wps/wp-4-notes.md), so the client follows the
// cmd/mcpbrowser/toolslist-probe wire protocol: initialize →
// notifications/initialized → tools/call, Mcp-Session-Id header, reply as
// plain JSON or SSE data-lines.
//
// One MCPClient value drives exactly one browser session keyed by run id
// (contract.go, R3): Open binds the key, every later call stamps it into
// session_id, Close releases it. Tool errors come back from the server as
// isError:true; text matching "browser session gone" is wrapped into
// ErrSessionGone so callers can errors.Is it (WP-4 notes contract).
// ---------------------------------------------------------------------------

// DefaultMCPEndpoint is the WP-4 streamable-HTTP default address.
const DefaultMCPEndpoint = "http://localhost:9101/"

// defaultCallTimeout bounds one tools/call round-trip when the caller's ctx
// carries no deadline (server-side screenshots may take up to 60 s).
const defaultCallTimeout = 90 * time.Second

// MCPClient implements Client over MCP streamable HTTP.
type MCPClient struct {
	url string
	hc  *http.Client

	mu          sync.Mutex
	nextID      int
	mcpSession  string // Mcp-Session-Id echoed by the server
	bound       string // run id passed to Open; empty until Open
	initialized bool
}

// compile-time proof the frozen seam is implemented.
var _ Client = (*MCPClient)(nil)

// NewMCPClient targets the mcpbrowser endpoint ("" → DefaultMCPEndpoint).
// The returned value is safe for concurrent use by one activity only in the
// sense of internal locking; per R3 it still owns exactly one session.
func NewMCPClient(url string) *MCPClient {
	if strings.TrimSpace(url) == "" {
		url = DefaultMCPEndpoint
	}
	return &MCPClient{url: url, hc: &http.Client{}}
}

// SetHTTPClient swaps the transport (tests behind httptest).
func (c *MCPClient) SetHTTPClient(hc *http.Client) { c.hc = hc }

// toolOut mirrors cmd/mcpbrowser's Out contract (field names frozen by WP-4).
type toolOut struct {
	OK        bool     `json:"ok"`
	Text      string   `json:"text,omitempty"`
	RelPath   string   `json:"rel_path,omitempty"`
	SHA256    string   `json:"sha256,omitempty"`
	SizeBytes int64    `json:"size_bytes,omitempty"`
	Error     string   `json:"error,omitempty"`
	Errors    []string `json:"errors,omitempty"`
}

// Open creates or resumes the browser session for runID and remembers it as
// this client's session key.
func (c *MCPClient) Open(ctx context.Context, runID string) error {
	if err := ValidateSessionID(runID); err != nil {
		return err
	}
	if err := c.ensureInit(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	c.bound = runID
	c.mu.Unlock()
	_, err := c.callTool(ctx, "open", map[string]any{"session_id": runID})
	return err
}

// session returns the bound run id or an explicit error (a call before Open
// is a wiring bug, never a silent no-op).
func (c *MCPClient) session() (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bound == "" {
		return "", fmt.Errorf("%w: MCP client has no session — call Open first", ErrSessionGone)
	}
	return c.bound, nil
}

// Navigate implements Client.
func (c *MCPClient) Navigate(ctx context.Context, url string) error {
	sid, err := c.session()
	if err != nil {
		return err
	}
	_, err = c.callTool(ctx, "navigate", map[string]any{"session_id": sid, "url": url})
	return err
}

// Click implements Client.
func (c *MCPClient) Click(ctx context.Context, selector string) error {
	sid, err := c.session()
	if err != nil {
		return err
	}
	_, err = c.callTool(ctx, "click", map[string]any{"session_id": sid, "selector": selector})
	return err
}

// Fill implements Client.
func (c *MCPClient) Fill(ctx context.Context, selector, text string) error {
	sid, err := c.session()
	if err != nil {
		return err
	}
	_, err = c.callTool(ctx, "fill", map[string]any{"session_id": sid, "selector": selector, "text": text})
	return err
}

// Screenshot implements Client: the server writes the PNG into the run
// workspace and returns FileRef fields; bytes never travel through this
// client or any payload (B1).
func (c *MCPClient) Screenshot(ctx context.Context, name string, full bool) (domain.FileRef, error) {
	sid, err := c.session()
	if err != nil {
		return domain.FileRef{}, err
	}
	out, err := c.callTool(ctx, "screenshot", map[string]any{"session_id": sid, "name": name, "full_page": full})
	if err != nil {
		return domain.FileRef{}, err
	}
	ref := domain.FileRef{
		RelPath:  out.RelPath,
		Kind:     "screenshot",
		SHA256:   out.SHA256,
		Size:     out.SizeBytes,
		MimeType: "image/png",
	}
	if err := ref.Validate(); err != nil {
		return domain.FileRef{}, fmt.Errorf("mcp screenshot: %w", err)
	}
	return ref, nil
}

// TextContent implements Client. A missing selector surfaces as an error
// (server contract), matching the Client doc.
func (c *MCPClient) TextContent(ctx context.Context, selector string) (string, error) {
	sid, err := c.session()
	if err != nil {
		return "", err
	}
	out, err := c.callTool(ctx, "text", map[string]any{"session_id": sid, "selector": selector})
	if err != nil {
		return "", err
	}
	return out.Text, nil
}

// ConsoleErrors implements Client.
func (c *MCPClient) ConsoleErrors(ctx context.Context) ([]string, error) {
	sid, err := c.session()
	if err != nil {
		return nil, err
	}
	out, err := c.callTool(ctx, "console_errors", map[string]any{"session_id": sid})
	if err != nil {
		return nil, err
	}
	return out.Errors, nil
}

// Close implements Client: idempotent on the server, safe to defer.
func (c *MCPClient) Close(ctx context.Context) error {
	sid, err := c.session()
	if err != nil {
		return nil // nothing was ever opened — closing is a no-op
	}
	_, err = c.callTool(ctx, "close", map[string]any{"session_id": sid})
	return err
}

// ---- JSON-RPC plumbing (toolslist-probe wire protocol) ----------------------

func (c *MCPClient) ensureInit(ctx context.Context) error {
	c.mu.Lock()
	initialized := c.initialized
	c.mu.Unlock()
	if initialized {
		return nil
	}
	res, err := c.rpc(ctx, "initialize", map[string]any{
		"protocolVersion": "2025-06-18",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "forge-qa-mcpclient", "version": "0.1.0"},
	})
	if err != nil {
		return fmt.Errorf("mcp initialize: %w", err)
	}
	if len(res) == 0 {
		return fmt.Errorf("mcp initialize: empty result")
	}
	if err := c.notify(ctx, "notifications/initialized", map[string]any{}); err != nil {
		return fmt.Errorf("mcp initialized notify: %w", err)
	}
	c.mu.Lock()
	c.initialized = true
	c.mu.Unlock()
	return nil
}

func (c *MCPClient) callTool(ctx context.Context, name string, args map[string]any) (*toolOut, error) {
	if err := c.ensureInit(ctx); err != nil {
		return nil, err
	}
	res, err := c.rpc(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return nil, fmt.Errorf("mcp %s: %w", name, err)
	}
	out, err := decodeToolResult(name, res)
	if err != nil {
		return nil, fmt.Errorf("mcp %s: %w", name, err)
	}
	return out, nil
}

// decodeToolResult turns a tools/call result into the typed Out: structured
// content wins, else the first text block parsed as JSON, else raw text.
// isError:true becomes a Go error; "browser session gone" is wrapped into
// ErrSessionGone (errors.Is-able) per the WP-4 client contract.
func decodeToolResult(name string, res map[string]any) (*toolOut, error) {
	isErr, _ := res["isError"].(bool)
	out := &toolOut{}
	if sc, ok := res["structuredContent"].(map[string]any); ok && len(sc) > 0 {
		b, _ := json.Marshal(sc)
		if err := json.Unmarshal(b, out); err != nil {
			return nil, fmt.Errorf("decode structuredContent: %w", err)
		}
	} else if txt := firstTextBlock(res); txt != "" {
		if json.Unmarshal([]byte(txt), out) != nil {
			out.Text = txt // not JSON — plain human-readable tool text
			out.OK = true
		}
	}
	text := strings.TrimSpace(out.Text)
	if text == "" {
		text = firstTextBlock(res)
	}
	if isErr {
		if out.Error != "" {
			text = out.Error
		}
		return nil, wrapToolError(text)
	}
	return out, nil
}

// wrapToolError classifies server tool text: the WP-4 "browser session gone"
// marker becomes the package sentinel so QA can detect re-open need.
func wrapToolError(text string) error {
	if strings.Contains(text, ErrSessionGone.Error()) {
		return fmt.Errorf("%w (via mcp): %s", ErrSessionGone, text)
	}
	return fmt.Errorf("mcp tool error: %s", text)
}

func firstTextBlock(res map[string]any) string {
	blocks, _ := res["content"].([]any)
	for _, bv := range blocks {
		b, _ := bv.(map[string]any)
		if b == nil {
			continue
		}
		if t, _ := b["type"].(string); t == "text" {
			if s, _ := b["text"].(string); s != "" {
				return s
			}
		}
	}
	return ""
}

type rpcMessage struct {
	JSONRPC string `json:"jsonrpc"`
	ID      int    `json:"id,omitempty"`
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

// rpc performs one request/response round-trip; notify one-way post.
func (c *MCPClient) rpc(ctx context.Context, method string, params any) (map[string]any, error) {
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	c.mu.Unlock()
	return c.post(ctx, rpcMessage{JSONRPC: "2.0", ID: id, Method: method, Params: params})
}

func (c *MCPClient) notify(ctx context.Context, method string, params any) error {
	res, err := c.post(ctx, rpcMessage{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return err
	}
	if e, ok := res["error"]; ok {
		return fmt.Errorf("%v", e)
	}
	return nil
}

func (c *MCPClient) post(ctx context.Context, msg rpcMessage) (map[string]any, error) {
	callCtx := ctx
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, defaultCallTimeout)
		defer cancel()
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	c.mu.Lock()
	sid := c.mcpSession
	c.mu.Unlock()
	if sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("POST %s: %w", c.url, err)
	}
	defer resp.Body.Close()
	if got := resp.Header.Get("Mcp-Session-Id"); got != "" {
		c.mu.Lock()
		c.mcpSession = got
		c.mu.Unlock()
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("read reply: %w", err)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("http %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if strings.Contains(resp.Header.Get("Content-Type"), "event-stream") {
		var last map[string]any
		sc := bufio.NewScanner(bytes.NewReader(raw))
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				var m map[string]any
				if json.Unmarshal([]byte(data), &m) == nil {
					last = m
				}
			}
		}
		if last == nil {
			return nil, fmt.Errorf("no data lines in SSE reply")
		}
		return unwrapReply(last)
	}
	if len(bytes.TrimSpace(raw)) == 0 { // notifications may get 202 Accepted
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("decode %q: %w", raw, err)
	}
	return unwrapReply(m)
}

// unwrapReply maps the JSON-RPC envelope: transport-level error becomes a Go
// error, "result" is returned; notifications reply with an empty map.
func unwrapReply(m map[string]any) (map[string]any, error) {
	if e, ok := m["error"]; ok {
		return nil, fmt.Errorf("json-rpc error: %v", e)
	}
	if res, ok := m["result"].(map[string]any); ok {
		return res, nil
	}
	if _, ok := m["result"]; ok {
		return map[string]any{}, nil
	}
	return map[string]any{}, nil
}
