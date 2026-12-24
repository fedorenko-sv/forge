// WP-6 unit tests: MCPClient against a scripted fake MCP server over
// httptest (no live infra), wire contract per cmd/mcpbrowser/toolslist-probe.
package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// fakeMCP is a minimal streamable-HTTP MCP endpoint: it validates the
// initialize handshake, echoes Mcp-Session-Id and answers tools/call from a
// scripted per-tool reply queue (FIFO; default = generic ok).
type fakeMCP struct {
	mu       sync.Mutex
	calls    []fakeCall
	scripts  map[string][]map[string]any // tool name -> queued tools/call results
	session  string
	useSSE   bool
	initSeen int
}

type fakeCall struct {
	Method string
	Tool   string
	Args   map[string]any
	SessID string // Mcp-Session-Id header seen on this request
}

func newFakeMCP(t *testing.T) (*fakeMCP, *MCPClient) {
	t.Helper()
	f := &fakeMCP{scripts: map[string][]map[string]any{}, session: "mcp-sess-1"}
	srv := httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(srv.Close)
	c := NewMCPClient(srv.URL + "/")
	return f, c
}

func (f *fakeMCP) handle(w http.ResponseWriter, r *http.Request) {
	var msg struct {
		ID     int            `json:"id"`
		Method string         `json:"method"`
		Params map[string]any `json:"params"`
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&msg); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	call := fakeCall{Method: msg.Method, SessID: r.Header.Get("Mcp-Session-Id")}
	if name, _ := msg.Params["name"].(string); name != "" {
		call.Tool = name
		call.Args, _ = msg.Params["arguments"].(map[string]any)
	}
	f.calls = append(f.calls, call)
	f.mu.Unlock()

	w.Header().Set("Mcp-Session-Id", f.session)
	switch msg.Method {
	case "initialize":
		f.mu.Lock()
		f.initSeen++
		f.mu.Unlock()
		f.reply(w, msg.ID, map[string]any{
			"protocolVersion": "2025-06-18",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "fake-mcpbrowser", "version": "test"},
		}, false)
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted) // 202, empty body
	case "tools/call":
		f.mu.Lock()
		var res map[string]any = map[string]any{"content": []any{map[string]any{"type": "text", "text": `{"ok":true}`}}}
		if q := f.scripts[call2Tool(msg.Params)]; len(q) > 0 {
			res = q[0]
			f.scripts[call2Tool(msg.Params)] = q[1:]
		}
		f.mu.Unlock()
		f.reply(w, msg.ID, res, false)
	default:
		f.replyErr(w, msg.ID, -32601, "method not found: "+msg.Method)
	}
}

func call2Tool(params map[string]any) string {
	s, _ := params["name"].(string)
	return s
}

// reply writes a JSON-RPC result envelope, as SSE when useSSE is set.
func (f *fakeMCP) reply(w http.ResponseWriter, id int, res map[string]any, _ bool) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "result": res})
	if f.useSSE {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", body)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (f *fakeMCP) replyErr(w http.ResponseWriter, id, code int, text string) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id,
		"error": map[string]any{"code": code, "message": text}})
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// toolResult builds a tools/call result from the typed Out JSON the real
// mcpbrowser returns in content[0].text.
func toolResult(outJSON string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": outJSON}}}
}

func toolError(text string) map[string]any {
	return map[string]any{"isError": true,
		"content": []any{map[string]any{"type": "text", "text": text}}}
}

func (f *fakeMCP) script(tool string, results ...map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.scripts[tool] = append(f.scripts[tool], results...)
}

func (f *fakeMCP) log() []fakeCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]fakeCall(nil), f.calls...)
}

// The client must speak the frozen wire protocol: initialize →
// notifications/initialized → tools/call, carrying Mcp-Session-Id on every
// request after the handshake (probe semantics).
func TestMCPClientHandshakeAndSessionHeader(t *testing.T) {
	f, c := newFakeMCP(t)
	if err := c.Open(context.Background(), "run-77"); err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := c.Navigate(context.Background(), "http://example.test/run-77/"); err != nil {
		t.Fatalf("Navigate: %v", err)
	}
	log := f.log()
	if log[0].Method != "initialize" || log[1].Method != "notifications/initialized" {
		t.Fatalf("handshake order broken: %+v", log)
	}
	if log[0].SessID != "" {
		t.Error("initialize must not send a session id yet")
	}
	for _, call := range log[1:] {
		if call.SessID != f.session {
			t.Errorf("%s/%s: Mcp-Session-Id=%q want %q", call.Method, call.Tool, call.SessID, f.session)
		}
	}
	// Every tool call must stamp session_id with the bound run id (R3: one
	// client value == one browser session).
	for _, call := range log {
		if call.Tool == "" {
			continue
		}
		if got := call.Args["session_id"]; got != "run-77" {
			t.Errorf("tool %s: session_id=%v want run-77", call.Tool, got)
		}
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	last := f.log()[len(f.log())-1]
	if last.Tool != "close" {
		t.Errorf("last call tool=%q want close", last.Tool)
	}
}

// SSE-framed replies (the server may answer event-stream on POST) must parse.
func TestMCPClientParsesSSEReply(t *testing.T) {
	f, c := newFakeMCP(t)
	f.useSSE = true
	f.script("text", toolResult(`{"ok":true,"text":"Forge WP-4 live"}`))
	if err := c.Open(context.Background(), "run-sse"); err != nil {
		t.Fatal(err)
	}
	got, err := c.TextContent(context.Background(), "body")
	if err != nil {
		t.Fatalf("TextContent: %v", err)
	}
	if got != "Forge WP-4 live" {
		t.Fatalf("text=%q", got)
	}
}

// screenshot must surface the FileRef contract (rel path, sha, size, kind).
func TestMCPClientScreenshotFileRef(t *testing.T) {
	f, c := newFakeMCP(t)
	f.script("screenshot", toolResult(`{"ok":true,"rel_path":"run-9/qa/live_shot.png","sha256":"ab12","size_bytes":6477}`))
	if err := c.Open(context.Background(), "run-9"); err != nil {
		t.Fatal(err)
	}
	ref, err := c.Screenshot(context.Background(), "live_shot", true)
	if err != nil {
		t.Fatal(err)
	}
	want := domain.FileRef{RelPath: "run-9/qa/live_shot.png", Kind: "screenshot", SHA256: "ab12", Size: 6477, MimeType: "image/png"}
	if ref != want {
		t.Fatalf("ref=%+v want %+v", ref, want)
	}
	if call := f.log()[len(f.log())-1]; call.Args["full_page"] != true {
		t.Errorf("full_page not forwarded: %+v", call.Args)
	}
}

// isError:true with the WP-4 marker must be Is-able as browser.ErrSessionGone;
// other tool errors stay plain.
func TestMCPClientToolErrors(t *testing.T) {
	f, c := newFakeMCP(t)
	if err := c.Open(context.Background(), "run-err"); err != nil {
		t.Fatal(err)
	}
	f.script("navigate", toolError(`browser session gone: session "run-err" closed explicitly at 2026-12-25T00:00:00Z`))
	err := c.Navigate(context.Background(), "http://x.test/")
	if !errors.Is(err, ErrSessionGone) {
		t.Fatalf("session-gone not classified: %v", err)
	}
	f.script("click", toolError("element not found: #nope"))
	err = c.Click(context.Background(), "#nope")
	if err == nil || errors.Is(err, ErrSessionGone) {
		t.Fatalf("plain tool error misclassified: %v", err)
	}
	if !strings.Contains(err.Error(), "element not found") {
		t.Errorf("tool message lost: %v", err)
	}
}

// Calls before Open are a wiring bug, not a silent no-op (R3 spirit); Close
// before Open is a tolerated no-op (defer-safety on failure paths).
func TestMCPClientRequiresOpen(t *testing.T) {
	_, c := newFakeMCP(t)
	if err := c.Fill(context.Background(), "#x", "y"); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("Fill before Open: %v", err)
	}
	if err := c.Close(context.Background()); err != nil {
		t.Fatalf("Close before Open must be no-op, got %v", err)
	}
}

// structuredContent (SDK structured tool results) is preferred over text.
func TestMCPClientStructuredContentPreferred(t *testing.T) {
	f, c := newFakeMCP(t)
	f.script("console_errors", map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": "console.error: boom"}},
		"structuredContent": map[string]any{"ok": true, "text": "console.error: boom", "errors": []any{"console.error: boom"}},
	})
	if err := c.Open(context.Background(), "run-sc"); err != nil {
		t.Fatal(err)
	}
	errs, err := c.ConsoleErrors(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(errs) != 1 || errs[0] != "console.error: boom" {
		t.Fatalf("errors=%v", errs)
	}
}

// A jsonrpc-level error envelope surfaces as an error, not a panic.
func TestMCPClientRPCError(t *testing.T) {
	f, c := newFakeMCP(t)
	if err := c.Open(context.Background(), "run-rpc"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.scripts["__unknown__"] = nil
	f.mu.Unlock()
	// Force unknown tool path: client asks "text" but fake only handles known
	// methods; unknown tool names still land in tools/call → script queue is
	// empty → generic ok. Exercise the RPC error via a raw notify to a bogus
	// method instead.
	err := c.notify(context.Background(), "notifications/bogus", map[string]any{})
	if err == nil || !strings.Contains(err.Error(), "method not found") {
		t.Fatalf("rpc error not surfaced: %v", err)
	}
}
