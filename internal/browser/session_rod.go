package browser

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
	"github.com/go-rod/rod/lib/utils"
)

// Default per-operation budget when the caller's context has no deadline.
// Selector auto-waits fail within this window instead of hanging the activity.
const (
	defaultOpTimeout       = 30 * time.Second
	defaultScreenshotWait  = 60 * time.Second
	maxConsoleErrorsLogged = 500
)

// rodHub owns one lazy CDP connection to the shared headless Chromium
// (compose `chromium`, cfg.BrowserWS). Each session gets its own tab (page) on
// that connection — one activity == one session (R3). The browser process
// itself belongs to Docker: we connect, never launch, and on shutdown only the
// websocket is closed, never Browser.close (the container must survive).
type rodHub struct {
	addr string
	log  *slog.Logger

	mu      sync.Mutex
	ws      *cdp.WebSocket
	browser *rod.Browser
}

// RodDialer returns a Dialer backed by go-rod over CDP plus a shutdown func
// that closes the websocket connection (idempotent).
//
// addr may be "http(s)://host:port" (resolved via /json/version),
// "host:port" or a direct "ws(s)://.../devtools/browser/<id>" URL.
func RodDialer(addr string, log *slog.Logger) (Dialer, func() error) {
	if log == nil {
		log = slog.Default()
	}
	h := &rodHub{addr: addr, log: log}
	return h.dial, h.shutdown
}

func (h *rodHub) dial(ctx context.Context) (Driver, error) {
	b, err := h.connect(ctx)
	if err != nil {
		return nil, err
	}
	page, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		return nil, fmt.Errorf("cdp: new tab: %w", err)
	}
	return newRodDriver(page, h.log)
}

// connect lazily establishes (and caches) the CDP connection. A dead cached
// connection is re-established on the next dial so a chromium restart recovers
// without restarting the MCP server.
func (h *rodHub) connect(ctx context.Context) (*rod.Browser, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.browser != nil {
		return h.browser, nil
	}
	wsURL, err := resolveCDPURL(h.addr)
	if err != nil {
		return nil, err
	}
	ws := &cdp.WebSocket{}
	if err := ws.Connect(ctx, wsURL, nil); err != nil {
		return nil, fmt.Errorf("cdp: connect %s: %w", h.addr, err)
	}
	conn := cdp.New().Start(ws)
	b := rod.New().Client(conn).Logger(rodLogger(h.log)).NoDefaultDevice()
	// NoDefaultDevice: keep the container's native viewport instead of rod's
	// laptop emulation default; screenshots match the deployed layout.
	if err := b.Connect(); err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("cdp: initialize over %s: %w", h.addr, err)
	}
	// Bound the browser-level default context so forgotten pages still die
	// eventually; every op overlays its own shorter deadline.
	h.browser = b.Timeout(10 * time.Minute)
	h.ws = ws
	h.log.Info("cdp connected", "addr", h.addr)
	return h.browser, nil
}

// shutdown closes only the websocket, leaving the remote chromium alive.
func (h *rodHub) shutdown() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.browser = nil
	if h.ws == nil {
		return nil
	}
	err := h.ws.Close()
	h.ws = nil
	return err
}

// resolveCDPURL normalizes the configured address to a browser websocket URL.
func resolveCDPURL(addr string) (string, error) {
	if strings.HasPrefix(addr, "ws://") || strings.HasPrefix(addr, "wss://") {
		return addr, nil
	}
	resolved, err := launcher.ResolveURL(addr)
	if err != nil {
		return "", fmt.Errorf("cdp: resolve %s: %w", addr, err)
	}
	return resolved, nil
}

// rodLogger routes rod diagnostics through slog at debug level.
func rodLogger(l *slog.Logger) utils.Logger {
	return utils.Log(func(msg ...interface{}) {
		l.Debug("go-rod: " + fmt.Sprint(msg...))
	})
}

// rodDriver implements Driver over a single CDP page/tab, collecting JS
// console errors and uncaught exceptions for the lifetime of the session.
type rodDriver struct {
	page *rod.Page
	log  *slog.Logger

	// evCtx is cancelled by Close; it stops the console listener loop.
	evCancel context.CancelFunc

	closeOnce sync.Once
	closeErr  error

	mu   sync.Mutex
	errs []string
}

func newRodDriver(page *rod.Page, log *slog.Logger) (*rodDriver, error) {
	evCtx, evCancel := context.WithCancel(context.Background())
	d := &rodDriver{page: page, log: log, evCancel: evCancel}

	// Synchronously subscribe (this also enables the Runtime domain on the
	// page session) so console output from the very first navigate is caught;
	// the blocking event loop runs in the goroutine below.
	wait := page.Context(evCtx).EachEvent(
		d.onConsoleAPICalled,
		d.onExceptionThrown,
	)
	go func() {
		defer func() {
			// EachEvent restores (disables) the Runtime domain on exit; a dead
			// websocket may surface here — the session is ending anyway.
			if r := recover(); r != nil {
				log.Debug("console listener stopped", "reason", fmt.Sprint(r))
			}
		}()
		wait()
	}()
	return d, nil
}

func (d *rodDriver) onConsoleAPICalled(e *proto.RuntimeConsoleAPICalled) {
	if e == nil || e.Type != proto.RuntimeConsoleAPICalledTypeError {
		return
	}
	parts := make([]string, 0, len(e.Args))
	for _, a := range e.Args {
		if s := remoteObjectText(a); s != "" {
			parts = append(parts, s)
		}
	}
	if len(parts) == 0 {
		parts = append(parts, "(console error)")
	}
	d.addError("console." + string(e.Type) + ": " + strings.Join(parts, " "))
}

func (d *rodDriver) onExceptionThrown(e *proto.RuntimeExceptionThrown) {
	if e == nil || e.ExceptionDetails == nil {
		return
	}
	msg := e.ExceptionDetails.Text
	if desc := remoteObjectText(e.ExceptionDetails.Exception); desc != "" {
		msg = strings.TrimSpace(desc + " " + msg)
	}
	if e.ExceptionDetails.URL != "" {
		msg = fmt.Sprintf("%s (%s:%d)", msg, e.ExceptionDetails.URL, e.ExceptionDetails.LineNumber)
	}
	d.addError("exception: " + msg)
}

func (d *rodDriver) addError(msg string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.errs) < maxConsoleErrorsLogged {
		d.errs = append(d.errs, msg)
	}
}

// Navigate loads url and waits until the page stops loading.
func (d *rodDriver) Navigate(ctx context.Context, url string) error {
	ctx, cancel := opContext(ctx, defaultOpTimeout)
	defer cancel()
	if err := d.page.Context(ctx).Navigate(url); err != nil {
		return fmt.Errorf("navigate %s: %w", url, err)
	}
	if err := d.page.Context(ctx).WaitLoad(); err != nil {
		return fmt.Errorf("navigate %s: wait load: %w", url, err)
	}
	return nil
}

// Click waits for the selector and left-clicks it once.
func (d *rodDriver) Click(ctx context.Context, selector string) error {
	ctx, cancel := opContext(ctx, defaultOpTimeout)
	defer cancel()
	el, err := d.page.Context(ctx).Element(selector)
	if err != nil {
		return fmt.Errorf("click %q: %w", selector, err)
	}
	if err := el.Click(proto.InputMouseButtonLeft, 1); err != nil {
		return fmt.Errorf("click %q: %w", selector, err)
	}
	return nil
}

// Fill clears the input (best effort) and types text, with auto-wait.
func (d *rodDriver) Fill(ctx context.Context, selector, text string) error {
	ctx, cancel := opContext(ctx, defaultOpTimeout)
	defer cancel()
	el, err := d.page.Context(ctx).Element(selector)
	if err != nil {
		return fmt.Errorf("fill %q: %w", selector, err)
	}
	// Playwright-like fill replaces content; SelectAllText fails harmlessly on
	// empty inputs and non-editable fields, so its error is ignored.
	_ = el.SelectAllText()
	if err := el.Input(text); err != nil {
		return fmt.Errorf("fill %q: %w", selector, err)
	}
	return nil
}

// TextContent returns the visible text of the selector.
func (d *rodDriver) TextContent(ctx context.Context, selector string) (string, error) {
	ctx, cancel := opContext(ctx, defaultOpTimeout)
	defer cancel()
	el, err := d.page.Context(ctx).Element(selector)
	if err != nil {
		return "", fmt.Errorf("text %q: %w", selector, err)
	}
	txt, err := el.Text()
	if err != nil {
		return "", fmt.Errorf("text %q: %w", selector, err)
	}
	return txt, nil
}

// ScreenshotPNG captures the viewport or the full page as PNG.
func (d *rodDriver) ScreenshotPNG(full bool) ([]byte, error) {
	ctx, cancel := opContext(context.Background(), defaultScreenshotWait)
	defer cancel()
	img, err := d.page.Context(ctx).Screenshot(full, nil)
	if err != nil {
		return nil, fmt.Errorf("screenshot: %w", err)
	}
	return img, nil
}

// ConsoleErrors returns a copy of collected console errors/exceptions.
func (d *rodDriver) ConsoleErrors() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.errs) == 0 {
		return nil
	}
	out := make([]string, len(d.errs))
	copy(out, d.errs)
	return out
}

// Close stops the console listener and closes the tab (the shared browser
// connection and container stay alive).
func (d *rodDriver) Close() error {
	d.closeOnce.Do(func() {
		d.evCancel()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := d.page.Context(ctx).Close(); err != nil {
			d.closeErr = fmt.Errorf("close tab: %w", err)
		}
	})
	return d.closeErr
}

// opContext bounds an operation: the earlier of the caller deadline and def.
func opContext(ctx context.Context, def time.Duration) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, def)
}

// remoteObjectText renders a CDP RemoteObject as human text.
func remoteObjectText(o *proto.RuntimeRemoteObject) string {
	if o == nil {
		return ""
	}
	if !o.Value.Nil() {
		if s, ok := o.Value.Raw().(string); ok {
			return s
		}
		return o.Value.String() // raw JSON text for numbers/objects/arrays
	}
	if o.Description != "" {
		return o.Description
	}
	if o.UnserializableValue != "" {
		return string(o.UnserializableValue)
	}
	return ""
}
