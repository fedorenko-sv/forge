package browser

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ServeStreamableHTTP exposes the MCP server over the streamable HTTP
// transport on addr (default ":9101" — the integration default for WP-6's
// MCPClient). It blocks until ctx is cancelled or the listener fails.
// The browser session state lives in the Manager, not in the MCP transport,
// so any MCP client session can drive any already-opened run session.
func ServeStreamableHTTP(ctx context.Context, addr string, s *mcp.Server, log *slog.Logger) error {
	handler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return s }, nil)
	srv := &http.Server{Addr: addr, Handler: handler, ReadHeaderTimeout: defaultHTTPHeaderTimeout}

	errCh := make(chan error, 1)
	go func() {
		log.Info("forge-mcpbrowser listening (streamable http)", "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("mcpbrowser http: %w", err)
			return
		}
		errCh <- nil
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), httpShutdownWait)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Warn("mcpbrowser http shutdown", "err", err)
	}
	return nil
}

// ServeStdio exposes the MCP server over stdio (single client; local dev and
// MCP inspector). It blocks until ctx is cancelled or the session ends.
func ServeStdio(ctx context.Context, s *mcp.Server) error {
	return s.Run(ctx, &mcp.StdioTransport{})
}

const (
	defaultHTTPHeaderTimeout = 15 * time.Second
	httpShutdownWait         = 5 * time.Second
)
