//go:build cdp

package browser

import (
	"bytes"
	"context"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestCDPSmokeAgainstComposeChromium is the WP-4 acceptance smoke: connect to
// the compose chromium (BROWSER_WS_URL / localhost:9222), navigate, capture a
// screenshot to disk, and read back collected console errors. It SKIPS when
// port 9222 is unreachable so `go test ./...` stays green without infra:
//
//	go test -tags cdp ./internal/browser -run CDP -v
func TestCDPSmokeAgainstComposeChromium(t *testing.T) {
	addr := os.Getenv("BROWSER_WS_URL")
	if addr == "" {
		addr = "http://localhost:9222"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// Skip only when the endpoint is not there at all (no compose stack);
	// a reachable-but-broken browser must fail loudly, not skip.
	if !tcpReachable(ctx, cdpHostPort(addr)) {
		t.Skipf("CDP endpoint %s not deployed (tcp closed)", addr)
	}

	dial, shutdown := RodDialer(addr, testLog())
	if err := probeCDP(ctx, dial); err != nil {
		t.Fatalf("CDP endpoint %s unusable: %v", addr, err)
	}
	defer func() { _ = shutdown() }()

	mgr := NewManager(dial, time.Minute, testLog())
	const runID = "cdp-smoke-run"
	if err := mgr.Open(ctx, runID); err != nil {
		t.Fatalf("open session: %v", err)
	}
	defer mgr.Close(context.Background(), runID) //nolint:errcheck

	// Page with an h1, a console error and an uncaught exception.
	const page = `data:text/html,` +
		`<h1 id=t>forge-cdp-ok</h1>` +
		`<script>console.error('cdp-console-boom');undefined_fn_call();</script>`

	err := mgr.Do(ctx, runID, func(ctx context.Context, d Driver) error {
		if err := d.Navigate(ctx, page); err != nil {
			return err
		}
		txt, err := d.TextContent(ctx, "#t")
		if err != nil {
			return err
		}
		if txt != "forge-cdp-ok" {
			t.Errorf("TextContent = %q", txt)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("navigate/text: %v", err)
	}

	// Console collection is event-driven; poll briefly.
	var consoleErrs []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		if err := mgr.Do(ctx, runID, func(_ context.Context, d Driver) error {
			consoleErrs = d.ConsoleErrors()
			return nil
		}); err != nil {
			t.Fatalf("console_errors: %v", err)
		}
		if len(consoleErrs) > 0 {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("collected console errors: %q", strings.Join(consoleErrs, " | "))
	joined := strings.Join(consoleErrs, "\n")
	if !strings.Contains(joined, "cdp-console-boom") {
		t.Errorf("console error not captured: %q", joined)
	}
	if !strings.Contains(joined, "undefined_fn_call") {
		t.Errorf("uncaught exception not captured: %q", joined)
	}

	// Screenshot must be real PNG bytes, written jail-safe to disk.
	var png []byte
	err = mgr.Do(ctx, runID, func(_ context.Context, d Driver) error {
		var serr error
		png, serr = d.ScreenshotPNG(false)
		return serr
	})
	if err != nil {
		t.Fatalf("screenshot capture: %v", err)
	}
	if !bytes.HasPrefix(png, []byte("\x89PNG")) {
		t.Fatalf("capture is not PNG (%d bytes)", len(png))
	}
	root := t.TempDir()
	ref, err := WriteScreenshot(root, runID, "smoke ../../../escape", png)
	if err != nil {
		t.Fatalf("WriteScreenshot: %v", err)
	}
	if ref.RelPath != runID+"/qa/escape.png" {
		t.Fatalf("unexpected rel path %q", ref.RelPath)
	}
	onDisk, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ref.RelPath)))
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !bytes.Equal(onDisk, png) || int64(len(png)) != ref.Size {
		t.Fatal("screenshot bytes on disk differ from capture")
	}
	t.Logf("screenshot written: %s (%d bytes, sha256 %s…)", ref.RelPath, ref.Size, ref.SHA256[:12])

	// Explicit close, then re-use must fail with the gone error.
	if err := mgr.Close(ctx, runID); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := mgr.Do(ctx, runID, func(context.Context, Driver) error { return nil }); err == nil {
		t.Fatal("Do after Close must fail")
	}
}

// probeCDP dials once to check reachability; the driver is closed immediately.
func probeCDP(ctx context.Context, dial Dialer) error {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	drv, err := dial(cctx)
	if err != nil {
		return err
	}
	return drv.Close()
}

// tcpReachable reports whether host:port accepts a TCP connection.
func tcpReachable(ctx context.Context, hostPort string) bool {
	d := net.Dialer{Timeout: 2 * time.Second}
	conn, err := d.DialContext(ctx, "tcp", hostPort)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// cdpHostPort extracts host:port from the configured CDP address.
func cdpHostPort(addr string) string {
	if u, err := url.Parse(addr); err == nil && u.Host != "" {
		if u.Port() == "" {
			switch u.Scheme {
			case "https", "wss":
				return u.Host + ":443"
			default:
				return u.Host + ":80"
			}
		}
		return u.Host
	}
	if !strings.Contains(addr, ":") {
		return addr + ":9222" // launcher.ResolveURL convention: bare port/host
	}
	return addr
}
