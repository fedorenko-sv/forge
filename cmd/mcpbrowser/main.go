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
	"net/http"
	"os"

	"github.com/modelcontextprotocol/go-sdk/mcp"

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
}

func newServer(cfg *config.Config, log *slog.Logger) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: "forge-mcpbrowser", Version: "0.1.0"}, nil)

	notImpl := func(tool string) func(context.Context, *mcp.CallToolRequest, any) (*mcp.CallToolResult, Out, error) {
		return func(_ context.Context, _ *mcp.CallToolRequest, _ any) (*mcp.CallToolResult, Out, error) {
			return nil, Out{Error: "WP-4 implements " + tool + " (docs/PLAN.md)"}, nil
		}
	}

	mcp.AddTool(s, &mcp.Tool{Name: "open", Description: "create/resume a browser session for a run"},
		mcpAdd[OpenIn](notImpl("open")))
	mcp.AddTool(s, &mcp.Tool{Name: "navigate", Description: "goto URL in the session"},
		mcpAdd[NavigateIn](notImpl("navigate")))
	mcp.AddTool(s, &mcp.Tool{Name: "click", Description: "click a selector (auto-wait)"},
		mcpAdd[ClickIn](notImpl("click")))
	mcp.AddTool(s, &mcp.Tool{Name: "fill", Description: "fill an input (auto-wait)"},
		mcpAdd[FillIn](notImpl("fill")))
	mcp.AddTool(s, &mcp.Tool{Name: "screenshot", Description: "screenshot into the run workspace, returns FileRef fields"},
		mcpAdd[ScreenshotIn](notImpl("screenshot")))
	mcp.AddTool(s, &mcp.Tool{Name: "text", Description: "visible text of a selector"},
		mcpAdd[TextIn](notImpl("text")))
	mcp.AddTool(s, &mcp.Tool{Name: "console_errors", Description: "JS console errors collected in the session"},
		mcpAdd[ConsoleIn](notImpl("console_errors")))
	mcp.AddTool(s, &mcp.Tool{Name: "close", Description: "close the session (idempotent)"},
		mcpAdd[CloseIn](notImpl("close")))

	_ = cfg
	_ = log
	return s
}

// mcpAdd erases the concrete input type into `any` so all handlers share the
// notImpl shape; WP-4 replaces handlers with typed ones (AddTool derives
// schemas from the typed input).
func mcpAdd[In any](fn func(context.Context, *mcp.CallToolRequest, any) (*mcp.CallToolResult, Out, error)) func(context.Context, *mcp.CallToolRequest, In) (*mcp.CallToolResult, Out, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		return fn(ctx, req, in)
	}
}

func main() {
	httpAddr := flag.String("http", "", "serve streamable HTTP on this addr (e.g. :9101); empty = stdio")
	flag.Parse()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := config.Load()
	s := newServer(cfg, log)

	if *httpAddr != "" {
		handler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, nil)
		log.Info("forge-mcpbrowser (streamable http)", "addr", *httpAddr, "cdp", cfg.BrowserWS)
		if err := http.ListenAndServe(*httpAddr, handler); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	log.Info("forge-mcpbrowser (stdio)", "cdp", cfg.BrowserWS)
	if err := s.Run(context.Background(), &mcp.StdioTransport{}); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
