package browser

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDriver is a scriptable stand-in for a CDP page.
type fakeDriver struct {
	mu       sync.Mutex
	navURLs  []string
	closes   int
	pngData  []byte
	conErrs  []string
	texts    map[string]string
	closeErr error
}

func newFakeDriver() *fakeDriver {
	return &fakeDriver{pngData: []byte("\x89PNG-fake"), texts: map[string]string{"h1": "hello"}}
}

func (f *fakeDriver) Navigate(_ context.Context, url string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.navURLs = append(f.navURLs, url)
	return nil
}

func (f *fakeDriver) Click(_ context.Context, _ string) error   { return nil }
func (f *fakeDriver) Fill(_ context.Context, _, _ string) error { return nil }

func (f *fakeDriver) TextContent(_ context.Context, sel string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.texts[sel]; ok {
		return v, nil
	}
	return "", fmt.Errorf("text %q: not found", sel)
}

func (f *fakeDriver) ScreenshotPNG(bool) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pngData, nil
}

func (f *fakeDriver) ConsoleErrors() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.conErrs...)
}

func (f *fakeDriver) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	return f.closeErr
}

func (f *fakeDriver) closeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closes
}

// fakeClock drives TTL tests deterministically.
type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func testLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func newTestManager(t *testing.T, drivers ...*fakeDriver) (*Manager, *fakeClock, func() int) {
	t.Helper()
	var mu sync.Mutex
	idx, dials := 0, 0
	clock := &fakeClock{t: time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)}
	dial := func(context.Context) (Driver, error) {
		mu.Lock()
		defer mu.Unlock()
		dials++
		if idx < len(drivers) {
			d := drivers[idx]
			idx++
			return d, nil
		}
		return newFakeDriver(), nil
	}
	mgr := NewManager(dial, 10*time.Minute, testLog())
	mgr.SetClock(clock.Now)
	dialCount := func() int { mu.Lock(); defer mu.Unlock(); return dials }
	return mgr, clock, dialCount
}

func TestOpenResumeAndSingleDial(t *testing.T) {
	ctx := context.Background()
	mgr, _, dialCount := newTestManager(t)

	if err := mgr.Open(ctx, "run-1"); err != nil {
		t.Fatalf("first Open: %v", err)
	}
	if err := mgr.Open(ctx, "run-1"); err != nil {
		t.Fatalf("resume Open: %v", err)
	}
	if n := dialCount(); n != 1 {
		t.Fatalf("resume must not re-dial, dials=%d", n)
	}
}

func TestOpenInvalidID(t *testing.T) {
	ctx := context.Background()
	mgr, _, _ := newTestManager(t)
	for _, bad := range []string{"", "..", "../evil", "a/b", `a\b`, "a:b", "run 1", "x?y", strings.Repeat("r", 129)} {
		if err := mgr.Open(ctx, bad); !errors.Is(err, ErrInvalidSessionID) {
			t.Errorf("Open(%q) = %v, want ErrInvalidSessionID", bad, err)
		}
	}
}

func TestSessionIdleTTLExpires(t *testing.T) {
	ctx := context.Background()
	drv := newFakeDriver()
	mgr, clock, _ := newTestManager(t, drv)

	if err := mgr.Open(ctx, "run-ttl"); err != nil {
		t.Fatal(err)
	}
	// Just under the TTL: still alive, and the operation refreshes the timer.
	clock.Advance(9*time.Minute + 59*time.Second)
	if err := mgr.Do(ctx, "run-ttl", func(_ context.Context, d Driver) error {
		return d.Navigate(ctx, "http://example.test")
	}); err != nil {
		t.Fatalf("op just under TTL must succeed: %v", err)
	}
	// 9:59 after that op is still under TTL again (the op refreshed it).
	clock.Advance(9*time.Minute + 59*time.Second)
	if err := mgr.Do(ctx, "run-ttl", func(context.Context, Driver) error { return nil }); err != nil {
		t.Fatalf("op must still succeed after refresh: %v", err)
	}
	// Now cross the TTL without touching the session.
	clock.Advance(10 * time.Minute)
	err := mgr.Do(ctx, "run-ttl", func(context.Context, Driver) error { return nil })
	if !errors.Is(err, ErrSessionGone) {
		t.Fatalf("expired Do error = %v, want ErrSessionGone", err)
	}
	if !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired error must say so explicitly, got: %v", err)
	}
	if drv.closeCount() != 1 {
		t.Fatalf("expiry must close driver exactly once, closes=%d", drv.closeCount())
	}
	// Reaper path is idempotent with the lazy expiry.
	mgr.Reap()
	if drv.closeCount() != 1 {
		t.Fatalf("Reap after lazy expiry must not double-close, closes=%d", drv.closeCount())
	}
}

func TestReapClosesIdleSessions(t *testing.T) {
	ctx := context.Background()
	drv := newFakeDriver()
	mgr, clock, _ := newTestManager(t, drv)
	if err := mgr.Open(ctx, "run-a"); err != nil {
		t.Fatal(err)
	}
	clock.Advance(10*time.Minute + time.Second)
	mgr.Reap()
	if drv.closeCount() != 1 {
		t.Fatalf("Reap must close idle driver, closes=%d", drv.closeCount())
	}
	err := mgr.Do(ctx, "run-a", func(context.Context, Driver) error { return nil })
	if !errors.Is(err, ErrSessionGone) || !strings.Contains(err.Error(), "expired after 10m0s idle") {
		t.Fatalf("want explicit expired error, got %v", err)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	ctx := context.Background()
	drv := newFakeDriver()
	mgr, _, _ := newTestManager(t, drv)

	if err := mgr.Open(ctx, "run-c"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := mgr.Close(ctx, "run-c"); err != nil {
			t.Fatalf("Close #%d must be nil, got %v", i, err)
		}
	}
	if drv.closeCount() != 1 {
		t.Fatalf("driver must be closed exactly once, closes=%d", drv.closeCount())
	}
	// Close of a never-opened session is also a no-op success.
	if err := mgr.Close(ctx, "never-opened"); err != nil {
		t.Fatalf("Close(unknown) = %v, want nil", err)
	}
	// Using a closed session fails explicitly, saying "closed".
	err := mgr.Do(ctx, "run-c", func(context.Context, Driver) error { return nil })
	if !errors.Is(err, ErrSessionGone) || !strings.Contains(err.Error(), "closed explicitly") {
		t.Fatalf("want explicit closed error, got %v", err)
	}
}

func TestUnknownSessionErrorIsExplicit(t *testing.T) {
	ctx := context.Background()
	mgr, _, _ := newTestManager(t)
	err := mgr.Do(ctx, "ghost", func(context.Context, Driver) error { return nil })
	if !errors.Is(err, ErrSessionGone) || !strings.Contains(err.Error(), "never opened") {
		t.Fatalf("want 'never opened' gone-error, got %v", err)
	}
}

func TestOpenAfterCloseStartsFresh(t *testing.T) {
	ctx := context.Background()
	d1, d2 := newFakeDriver(), newFakeDriver()
	mgr, _, _ := newTestManager(t, d1, d2)

	if err := mgr.Open(ctx, "run-r"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Close(ctx, "run-r"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Open(ctx, "run-r"); err != nil {
		t.Fatal(err)
	}
	// Fresh session: the old tombstone must be gone and ops must reach the new driver.
	if err := mgr.Do(ctx, "run-r", func(ctx context.Context, d Driver) error {
		return d.Navigate(ctx, "http://new.test")
	}); err != nil {
		t.Fatal(err)
	}
	if len(d1.navURLs) != 0 || len(d2.navURLs) != 1 {
		t.Fatalf("navigation hit the wrong driver: d1=%v d2=%v", d1.navURLs, d2.navURLs)
	}
}

func TestCloseAll(t *testing.T) {
	ctx := context.Background()
	d1, d2 := newFakeDriver(), newFakeDriver()
	mgr, _, _ := newTestManager(t, d1, d2)
	if err := mgr.Open(ctx, "run-x"); err != nil {
		t.Fatal(err)
	}
	if err := mgr.Open(ctx, "run-y"); err != nil {
		t.Fatal(err)
	}
	mgr.CloseAll(ctx)
	if d1.closeCount() != 1 || d2.closeCount() != 1 {
		t.Fatalf("CloseAll must close every session once: %d/%d", d1.closeCount(), d2.closeCount())
	}
	// After CloseAll the ids report as explicitly closed, and reopen works.
	if err := mgr.Do(ctx, "run-x", func(context.Context, Driver) error { return nil }); !errors.Is(err, ErrSessionGone) {
		t.Fatalf("want gone-error after CloseAll, got %v", err)
	}
}

func TestConcurrentSessionsIndependent(t *testing.T) {
	ctx := context.Background()
	mgr, _, _ := newTestManager(t)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("run-%d", i)
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := mgr.Open(ctx, id); err != nil {
				t.Errorf("open %s: %v", id, err)
				return
			}
			for j := 0; j < 20; j++ {
				if err := mgr.Do(ctx, id, func(context.Context, Driver) error { return nil }); err != nil {
					t.Errorf("do %s: %v", id, err)
					return
				}
			}
			if err := mgr.Close(ctx, id); err != nil {
				t.Errorf("close %s: %v", id, err)
			}
		}()
	}
	wg.Wait()
}

func TestValidateSessionIDAcceptsWorkflowIDs(t *testing.T) {
	for _, ok := range []string{"forge-run-01HZX", "run_1.done", "abc-123", "a"} {
		if err := ValidateSessionID(ok); err != nil {
			t.Errorf("ValidateSessionID(%q) = %v, want nil", ok, err)
		}
	}
}
