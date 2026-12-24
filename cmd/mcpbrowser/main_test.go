package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fedorenko-sv/forge/internal/browser"
	"github.com/fedorenko-sv/forge/internal/config"
)

// stubDriver records calls; stands in for the go-rod CDP driver.
type stubDriver struct {
	mu      sync.Mutex
	navURLs []string
	fills   [][2]string
	png     []byte
	errs    []string
}

func (d *stubDriver) Navigate(_ context.Context, url string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.navURLs = append(d.navURLs, url)
	return nil
}
func (d *stubDriver) Click(_ context.Context, _ string) error { return nil }
func (d *stubDriver) Fill(_ context.Context, sel, txt string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.fills = append(d.fills, [2]string{sel, txt})
	return nil
}
func (d *stubDriver) TextContent(_ context.Context, sel string) (string, error) {
	return "text for " + sel, nil
}
func (d *stubDriver) ScreenshotPNG(bool) ([]byte, error) { return d.png, nil }
func (d *stubDriver) ConsoleErrors() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.errs...)
}
func (d *stubDriver) Close() error { return nil }

// connectServer runs the MCP server over an in-memory transport pair and
// returns a live client session.
func connectServer(t *testing.T, root string, dial browser.Dialer) (*mcp.ClientSession, *browser.Manager) {
	t.Helper()
	cfg := &config.Config{WorkspaceRoot: root, BrowserWS: "http://cdp.invalid:9222"}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	s, mgr, err := newServer(cfg, log, dial, "")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	serverTransport, clientTransport := mcp.NewInMemoryTransports()
	runErr := make(chan error, 1)
	go func() { runErr <- s.Run(ctx, serverTransport) }()

	client := mcp.NewClient(&mcp.Implementation{Name: "wp4-test", Version: "0"}, nil)
	cs, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() {
		_ = cs.Close()
		if err := <-runErr; err != nil && ctx.Err() == nil {
			t.Errorf("server run: %v", err)
		}
	})
	return cs, mgr
}

func callTool(t *testing.T, cs *mcp.ClientSession, name string, args any) (*mcp.CallToolResult, Out) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("CallTool(%s): %v", name, err)
	}
	var out Out
	if res.StructuredContent != nil {
		raw, _ := json.Marshal(res.StructuredContent)
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode %s structured content %s: %v", name, raw, err)
		}
	}
	return res, out
}

func resultText(res *mcp.CallToolResult) string {
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String()
}

func TestToolsListMatchesContract(t *testing.T) {
	root := t.TempDir()
	cs, _ := connectServer(t, root, func(context.Context) (browser.Driver, error) { return &stubDriver{png: []byte("x")}, nil })

	list, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	// Verbatim record for docs/wps/wp-4-notes.md (tools/list acceptance log).
	dump, _ := json.MarshalIndent(list, "", "  ")
	t.Logf("tools/list output:\n%s", dump)

	var got []string
	for _, tool := range list.Tools {
		got = append(got, tool.Name)
	}
	// The SDK serves tools sorted by name; compare as sets.
	want := append([]string(nil), toolNames...)
	sort.Strings(want)
	sort.Strings(got)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("tools/list = %v, want %v", got, want)
	}
	for _, tool := range list.Tools {
		if tool.InputSchema == nil {
			t.Fatalf("tool %q has no input schema", tool.Name)
		}
	}
}

func TestToolRoundTripOverWire(t *testing.T) {
	root := t.TempDir()
	png := []byte("\x89PNG\r\n\x1a\nwired-bytes")
	drv := &stubDriver{png: png, errs: []string{"console.error: boom"}}

	cs, mgr := connectServer(t, root, func(context.Context) (browser.Driver, error) { return drv, nil })
	ctx := context.Background()

	if res, out := callTool(t, cs, "open", OpenIn{SessionID: "run-77"}); res.IsError || !out.OK {
		t.Fatalf("open: isError=%v out=%+v text=%q", res.IsError, out, resultText(res))
	}
	if res, out := callTool(t, cs, "navigate", NavigateIn{SessionID: "run-77", URL: "http://demo.test/"}); res.IsError || out.Text != "http://demo.test/" {
		t.Fatalf("navigate: %+v text=%q", out, resultText(res))
	}
	if len(drv.navURLs) != 1 || drv.navURLs[0] != "http://demo.test/" {
		t.Fatalf("driver saw %v", drv.navURLs)
	}
	if res, _ := callTool(t, cs, "click", ClickIn{SessionID: "run-77", Selector: "#buy"}); res.IsError {
		t.Fatalf("click: %s", resultText(res))
	}
	if res, _ := callTool(t, cs, "fill", FillIn{SessionID: "run-77", Selector: "#name", Text: "Клиент"}); res.IsError {
		t.Fatalf("fill: %s", resultText(res))
	}
	if drv.fills[0] != [2]string{"#name", "Клиент"} {
		t.Fatalf("fill passthrough wrong: %v", drv.fills)
	}
	if res, out := callTool(t, cs, "text", TextIn{SessionID: "run-77", Selector: "h1"}); res.IsError || out.Text != "text for h1" {
		t.Fatalf("text: %+v %s", out, resultText(res))
	}

	// Screenshot must land on disk under the jail and return FileRef fields.
	res, out := callTool(t, cs, "screenshot", ScreenshotIn{SessionID: "run-77", Name: "01 home!", FullPage: true})
	if res.IsError {
		t.Fatalf("screenshot: %s", resultText(res))
	}
	sum := sha256.Sum256(png)
	if out.RelPath != "run-77/qa/01_home.png" || out.SHA256 != hex.EncodeToString(sum[:]) || out.SizeBytes != int64(len(png)) {
		t.Fatalf("screenshot FileRef wrong: %+v", out)
	}
	onDisk, err := os.ReadFile(filepath.Join(root, "run-77", "qa", "01_home.png"))
	if err != nil || string(onDisk) != string(png) {
		t.Fatalf("screenshot file on disk: %v (%d bytes)", err, len(onDisk))
	}

	if res, out := callTool(t, cs, "console_errors", ConsoleIn{SessionID: "run-77"}); res.IsError ||
		len(out.Errors) != 1 || out.Errors[0] != "console.error: boom" {
		t.Fatalf("console_errors: %+v", out)
	}

	// Explicit expired/closed-session error over the wire (R3).
	if res, _ := callTool(t, cs, "close", CloseIn{SessionID: "run-77"}); res.IsError {
		t.Fatalf("close: %s", resultText(res))
	}
	res, _ = callTool(t, cs, "navigate", NavigateIn{SessionID: "run-77", URL: "http://after-close.test"})
	if !res.IsError {
		t.Fatal("navigate after close must be an error result")
	}
	txt := resultText(res)
	if !strings.Contains(txt, "browser session gone") || !strings.Contains(txt, "closed explicitly") {
		t.Fatalf("closed-session error text not explicit: %q", txt)
	}

	// Invalid session id is rejected at the tool boundary too.
	if res, _ := callTool(t, cs, "open", OpenIn{SessionID: "../escape"}); !res.IsError ||
		!strings.Contains(resultText(res), "invalid session id") {
		t.Fatalf("bad session id: %s", resultText(res))
	}
	_ = ctx
	mgr.Reap() // exercise exported reaper; no-op here
}

func TestScreenshotMissingSessionErrors(t *testing.T) {
	root := t.TempDir()
	cs, _ := connectServer(t, root, func(context.Context) (browser.Driver, error) { return &stubDriver{}, nil })
	res, _ := callTool(t, cs, "screenshot", ScreenshotIn{SessionID: "ghost", Name: "x"})
	if !res.IsError || !strings.Contains(resultText(res), "never opened") {
		t.Fatalf("want never-opened error, got: %s", resultText(res))
	}
	// Dial failures surface as tool errors, not panics.
	cs2, _ := connectServer(t, root, func(context.Context) (browser.Driver, error) {
		return nil, os.ErrDeadlineExceeded
	})
	if res, _ := callTool(t, cs2, "open", OpenIn{SessionID: "dial-fail"}); !res.IsError {
		t.Fatalf("dial failure must error: %s", resultText(res))
	}
}
