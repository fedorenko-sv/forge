// Package browser is the seam between QA (WP-6, client side) and the MCP
// browser server (WP-4, server side). One Client value == one browser session
// keyed by run id; sessions must not outlive the BrowserQA activity (R3).
package browser

import (
	"context"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// Client is the QA-facing surface of the MCP browser server.
//
// WP-6 implements MCPClient on top of the MCP Go SDK client (streamable HTTP
// to cmd/mcpbrowser). WP-4 implements the server side over go-rod CDP
// (connect to cfg.BrowserWS; never launch local Chromium in the worker).
type Client interface {
	// Open starts (or resumes) the session for runID.
	Open(ctx context.Context, runID string) error
	Navigate(ctx context.Context, url string) error
	Click(ctx context.Context, selector string) error
	Fill(ctx context.Context, selector, text string) error
	// Screenshot captures the current viewport (or full page when full=true)
	// into the run workspace and returns its FileRef. Bytes never enter payloads.
	Screenshot(ctx context.Context, name string, full bool) (domain.FileRef, error)
	// TextContent returns visible text of the selector ("" + error if absent).
	TextContent(ctx context.Context, selector string) (string, error)
	// ConsoleErrors returns collected JS console errors so far.
	ConsoleErrors(ctx context.Context) ([]string, error)
	// Close tears the session down (idempotent).
	Close(ctx context.Context) error
}
