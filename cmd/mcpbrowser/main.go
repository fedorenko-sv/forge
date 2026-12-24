// Command mcpbrowser is Forge's own MCP server exposing browser automation
// tools (Playwright-like surface over CDP via go-rod). QA stage (WP-6) is its
// only client; headless Chromium is the chromedp/headless-shell container
// (cfg.BrowserWS), the server connects, never launches a local browser.
//
// WP-4 owns everything about tool implementations; tool NAMES and input
// shapes below are the contract with WP-6 (docs/PLAN.md).
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/fedorenko-sv/forge/internal/browser"
	"github.com/fedorenko-sv/forge/internal/config"
)

// Tool input/output contracts (frozen; JSON schema is derived from these).

type NavigateIn struct {
	SessionID string `json:"session_id" jsonschema:"run id owning the browser session"`
	URL       string `json:"url"`
}
type ClickIn struct {
	SessionID string `json:"session_id"`
	Selector  string `json:"selector"`
}
type FillIn struct {
	SessionID string `json:"session_id"`
	Selector  string `json:"selector"`
	Text      string `json:"text"`
}
type ScreenshotIn struct {
	SessionID string `json:"session_id"`
	Name      string `json:"name" jsonschema:"file name inside the run workspace"`
	FullPage  bool   `json:"full_page"`
}
type TextIn struct {
	SessionID string `json:"session_id"`
	Selector  string `json:"selector"`
}
type ConsoleIn struct {
	SessionID string `json:"session_id"`
}
type CloseIn struct {
	SessionID string `json:"session_id"`
}
type OpenIn struct {
	SessionID string `json:"session_id" jsonschema:"run id owning the browser session"`
}

// Out is the common tool result: workspace-relative artifact ref when relevant.
type Out struct {
	OK        bool   `json:"ok"`
	Text      string `json:"text,omitempty"`
	RelPath   string `json:"rel_path,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	SizeBytes int64  `json:"size_bytes,omitempty"`
	Error     string `json:"error,omitempty"`
	// Errors is the machine-readable console error list for console_errors
	// (WP-4 additive extension; Text keeps the joined, human-readable form).
	Errors []string `json:"errors,omitempty"`
}

// toolServer bundles the session manager and workspace root behind the typed
// MCP handlers. Handlers never touch go-rod directly — they go through
// browser.Manager, which enforces the idle TTL and the explicit
// ErrSessionGone error (architecture-review R3).
type toolServer struct {
	mgr  *browser.Manager
	root string // cfg.WorkspaceRoot — screenshots land in <root>/<run_id>/qa/
	log  *slog.Logger
}

// newServer builds the MCP server plus its session manager. dial is injected
// (production: browser.RodDialer; tests: a fake driver) so the whole tool
// surface is testable without a live CDP endpoint.
func newServer(cfg *config.Config, log *slog.Logger, dial browser.Dialer, ttl string) (*mcp.Server, *browser.Manager, error) {
	d, err := parseDurationOr(ttl, browser.DefaultSessionTTL)
	if err != nil {
		return nil, nil, err
	}
	mgr := browser.NewManager(dial, d, log)
	ts := &toolServer{mgr: mgr, root: cfg.WorkspaceRoot, log: log}

	s := mcp.NewServer(&mcp.Implementation{Name: "forge-mcpbrowser", Version: "0.1.0"}, nil)

	mcp.AddTool(s, &mcp.Tool{Name: "open", Description: "create/resume a browser session for a run"},
		ts.open)
	mcp.AddTool(s, &mcp.Tool{Name: "navigate", Description: "goto URL in the session"},
		ts.navigate)
	mcp.AddTool(s, &mcp.Tool{Name: "click", Description: "click a selector (auto-wait)"},
		ts.click)
	mcp.AddTool(s, &mcp.Tool{Name: "fill", Description: "fill an input (auto-wait)"},
		ts.fill)
	mcp.AddTool(s, &mcp.Tool{Name: "screenshot", Description: "screenshot into the run workspace, returns FileRef fields"},
		ts.screenshot)
	mcp.AddTool(s, &mcp.Tool{Name: "text", Description: "visible text of a selector"},
		ts.text)
	mcp.AddTool(s, &mcp.Tool{Name: "console_errors", Description: "JS console errors collected in the session"},
		ts.consoleErrors)
	mcp.AddTool(s, &mcp.Tool{Name: "close", Description: "close the session (idempotent)"},
		ts.close)

	return s, mgr, nil
}

// mcp.AddTool adapts these methods directly (ToolHandlerFor shape).

func ok() *Out { return &Out{OK: true} }

func (t *toolServer) open(ctx context.Context, _ *mcp.CallToolRequest, in OpenIn) (*mcp.CallToolResult, *Out, error) {
	if err := t.mgr.Open(ctx, in.SessionID); err != nil {
		return nil, nil, err
	}
	out := ok()
	out.Text = "session " + in.SessionID + " ready"
	return nil, out, nil
}

func (t *toolServer) navigate(ctx context.Context, _ *mcp.CallToolRequest, in NavigateIn) (*mcp.CallToolResult, *Out, error) {
	if in.URL == "" {
		return nil, nil, fmt.Errorf("navigate: url is required")
	}
	err := t.mgr.Do(ctx, in.SessionID, func(ctx context.Context, d browser.Driver) error {
		return d.Navigate(ctx, in.URL)
	})
	if err != nil {
		return nil, nil, err
	}
	out := ok()
	out.Text = in.URL
	return nil, out, nil
}

func (t *toolServer) click(ctx context.Context, _ *mcp.CallToolRequest, in ClickIn) (*mcp.CallToolResult, *Out, error) {
	if in.Selector == "" {
		return nil, nil, fmt.Errorf("click: selector is required")
	}
	err := t.mgr.Do(ctx, in.SessionID, func(ctx context.Context, d browser.Driver) error {
		return d.Click(ctx, in.Selector)
	})
	if err != nil {
		return nil, nil, err
	}
	return nil, ok(), nil
}

func (t *toolServer) fill(ctx context.Context, _ *mcp.CallToolRequest, in FillIn) (*mcp.CallToolResult, *Out, error) {
	if in.Selector == "" {
		return nil, nil, fmt.Errorf("fill: selector is required")
	}
	err := t.mgr.Do(ctx, in.SessionID, func(ctx context.Context, d browser.Driver) error {
		return d.Fill(ctx, in.Selector, in.Text)
	})
	if err != nil {
		return nil, nil, err
	}
	return nil, ok(), nil
}

// screenshot captures PNG bytes via the session driver, then writes them into
// the run workspace (atomic, sanitized name, path jail) and returns the
// FileRef fields — bytes never enter MCP/Temporal payloads (B1).
func (t *toolServer) screenshot(ctx context.Context, _ *mcp.CallToolRequest, in ScreenshotIn) (*mcp.CallToolResult, *Out, error) {
	var png []byte
	err := t.mgr.Do(ctx, in.SessionID, func(_ context.Context, d browser.Driver) error {
		var derr error
		png, derr = d.ScreenshotPNG(in.FullPage)
		return derr
	})
	if err != nil {
		return nil, nil, err
	}
	ref, err := browser.WriteScreenshot(t.root, in.SessionID, in.Name, png)
	if err != nil {
		return nil, nil, err
	}
	return nil, &Out{OK: true, RelPath: ref.RelPath, SHA256: ref.SHA256, SizeBytes: ref.Size}, nil
}

func (t *toolServer) text(ctx context.Context, _ *mcp.CallToolRequest, in TextIn) (*mcp.CallToolResult, *Out, error) {
	if in.Selector == "" {
		return nil, nil, fmt.Errorf("text: selector is required")
	}
	var got string
	err := t.mgr.Do(ctx, in.SessionID, func(ctx context.Context, d browser.Driver) error {
		var terr error
		got, terr = d.TextContent(ctx, in.Selector)
		return terr
	})
	if err != nil {
		return nil, nil, err
	}
	out := ok()
	out.Text = got
	return nil, out, nil
}

func (t *toolServer) consoleErrors(ctx context.Context, _ *mcp.CallToolRequest, in ConsoleIn) (*mcp.CallToolResult, *Out, error) {
	var errs []string
	err := t.mgr.Do(ctx, in.SessionID, func(_ context.Context, d browser.Driver) error {
		errs = d.ConsoleErrors()
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	out := ok()
	out.Errors = errs
	out.Text = strings.Join(errs, "\n")
	return nil, out, nil
}

// close is idempotent by contract (WP-6 defers it on failure paths too).
func (t *toolServer) close(ctx context.Context, _ *mcp.CallToolRequest, in CloseIn) (*mcp.CallToolResult, *Out, error) {
	if err := t.mgr.Close(ctx, in.SessionID); err != nil {
		return nil, nil, err
	}
	return nil, ok(), nil
}

func main() {
	httpAddr := flag.String("http", ":9101", "serve streamable HTTP on this addr (integration default for WP-6); ignored with -stdio")
	stdio := flag.Bool("stdio", false, "serve MCP over stdio instead of HTTP")
	ttl := flag.String("session-ttl", "", "browser session idle TTL (Go duration; default 10m)")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := config.Load()

	dial, shutdown := browser.RodDialer(cfg.BrowserWS, log)
	s, mgr, err := newServer(cfg, log, dial, *ttl)
	if err != nil {
		log.Error("mcpbrowser setup", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	mgr.StartReaper(ctx, 0)

	// Startup record of the tool surface (full tools/list output is exercised
	// and logged by the in-memory transport test, docs/wps/wp-4-notes.md).
	names := make([]string, 0, len(toolNames))
	names = append(names, toolNames...)
	log.Info("forge-mcpbrowser starting", "transport", transportName(*stdio), "http_addr", *httpAddr,
		"cdp", cfg.BrowserWS, "workspace", cfg.WorkspaceRoot, "session_ttl", mgr.TTL().String(),
		"tools", strings.Join(names, ","))

	if *stdio {
		err = browser.ServeStdio(ctx, s)
	} else {
		err = browser.ServeStreamableHTTP(ctx, *httpAddr, s, log)
	}

	mgr.CloseAll(context.Background())
	if serr := shutdown(); serr != nil {
		log.Warn("cdp shutdown", "err", serr)
	}
	if err != nil {
		log.Error("mcpbrowser stopped", "err", err)
		os.Exit(1)
	}
}

// toolNames mirrors the tools registered in newServer (order = registration).
var toolNames = []string{"open", "navigate", "click", "fill", "screenshot", "text", "console_errors", "close"}

func transportName(stdio bool) string {
	if stdio {
		return "stdio"
	}
	return "streamable-http"
}

func parseDurationOr(s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("-session-ttl: %w", err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("-session-ttl: must be positive, got %s", d)
	}
	return d, nil
}
