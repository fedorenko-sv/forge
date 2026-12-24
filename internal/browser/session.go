package browser

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
)

// DefaultSessionTTL is the idle lifetime of a browser session (architecture-review R3).
const DefaultSessionTTL = 10 * time.Minute

// maxTombstones bounds the closed/expired-session tombstone map so a misbehaving
// client cannot grow server memory without limit.
const maxTombstones = 4096

// ErrSessionGone is returned (wrapped, with a specific reason) when a tool call
// references a session that was explicitly closed, expired through idleness, or
// was never opened on this server. It is deliberately an explicit error, not a
// hang or a silent re-open (architecture-review R3): the QA activity decides
// whether to re-open.
var ErrSessionGone = errors.New("browser session gone")

// ErrInvalidSessionID rejects ids that cannot be used safely as workspace path
// segments (path jail starts at the session key itself).
var ErrInvalidSessionID = errors.New("browser: invalid session id")

// Driver is the minimal browser-session surface a Manager manages. The
// production driver is go-rod over CDP (session_rod.go); unit tests plug a fake
// driver in to exercise TTL/close semantics without a browser.
type Driver interface {
	Navigate(ctx context.Context, url string) error
	Click(ctx context.Context, selector string) error
	Fill(ctx context.Context, selector, text string) error
	TextContent(ctx context.Context, selector string) (string, error)
	// ScreenshotPNG captures the viewport (full=false) or full page (full=true).
	ScreenshotPNG(full bool) ([]byte, error)
	// ConsoleErrors returns the JS console errors collected so far.
	ConsoleErrors() []string
	// Close releases the session's browser-side resources. Must tolerate being
	// called once by the Manager; double-close is guarded by the Manager.
	Close() error
}

// Dialer creates a fresh browser session (one CDP page/tab) bound to one driver.
type Dialer func(ctx context.Context) (Driver, error)

// Manager keys live browser sessions by session id (== run id), enforces the
// idle TTL, and answers operations only against live sessions. All methods are
// safe for concurrent use.
type Manager struct {
	dial Dialer
	ttl  time.Duration
	log  *slog.Logger

	// now is injectable for deterministic TTL unit tests.
	now func() time.Time

	mu       sync.Mutex
	sessions map[string]*liveSession
	// tombstones remembers why a session stopped existing ("closed" or
	// "expired after ..."), so later calls get an explicit expired/closed error
	// instead of a generic "unknown session".
	tombstones map[string]tombstone
}

type tombstone struct {
	at     time.Time
	reason string
}

type liveSession struct {
	mu         sync.Mutex // guards closed + driver Close exactly-once
	drv        Driver
	lastActive time.Time
	closed     bool
}

// NewManager builds a Manager. ttl<=0 falls back to DefaultSessionTTL; a nil
// dialer panics — it is a wiring bug, not a runtime condition.
func NewManager(dial Dialer, ttl time.Duration, log *slog.Logger) *Manager {
	if dial == nil {
		panic("browser: NewManager requires a non-nil Dialer")
	}
	if log == nil {
		log = slog.Default()
	}
	if ttl <= 0 {
		ttl = DefaultSessionTTL
	}
	return &Manager{
		dial:       dial,
		ttl:        ttl,
		log:        log,
		now:        time.Now,
		sessions:   map[string]*liveSession{},
		tombstones: map[string]tombstone{},
	}
}

// SetClock overrides the time source (tests only).
func (m *Manager) SetClock(now func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.now = now
}

// TTL reports the configured idle lifetime.
func (m *Manager) TTL() time.Duration { return m.ttl }

// Open creates the session for id, or resumes (touches) an existing one.
// Idempotent: Open on a live session is a no-op touch. The dial happens under
// the manager lock so concurrent Opens of one id can never leak extra tabs.
func (m *Manager) Open(ctx context.Context, id string) error {
	if err := ValidateSessionID(id); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reapLocked(m.now())
	if ls, ok := m.sessions[id]; ok {
		ls.lastActive = m.now()
		delete(m.tombstones, id)
		return nil
	}
	drv, err := m.dial(ctx)
	if err != nil {
		return fmt.Errorf("browser: open session %q: %w", id, err)
	}
	m.sessions[id] = &liveSession{drv: drv, lastActive: m.now()}
	delete(m.tombstones, id)
	m.log.Info("browser session opened", "session", id, "sessions", len(m.sessions))
	return nil
}

// Do runs fn against the live session id, refreshing its idle timer first.
// Expired sessions are reaped lazily here even when no reaper is running.
func (m *Manager) Do(ctx context.Context, id string, fn func(ctx context.Context, drv Driver) error) error {
	if err := ValidateSessionID(id); err != nil {
		return err
	}
	drv, err := m.touch(id)
	if err != nil {
		return err
	}
	return fn(ctx, drv)
}

func (m *Manager) touch(id string) (Driver, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reapLocked(m.now())
	ls, ok := m.sessions[id]
	if !ok {
		return nil, m.goneErrorLocked(id)
	}
	ls.lastActive = m.now()
	return ls.drv, nil
}

// Close tears the session down. Idempotent: closing an already-closed, expired
// or unknown session returns nil (R3 — QA defers Close after a failure path too).
func (m *Manager) Close(_ context.Context, id string) error {
	if err := ValidateSessionID(id); err != nil {
		return err
	}
	m.mu.Lock()
	ls, ok := m.sessions[id]
	if ok {
		delete(m.sessions, id)
		m.putTombstoneLocked(id, tombstone{at: m.now(), reason: "closed explicitly"})
	}
	m.mu.Unlock()
	if !ok {
		return nil
	}
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.closed {
		return nil
	}
	ls.closed = true
	if err := ls.drv.Close(); err != nil {
		m.log.Warn("browser session close error", "session", id, "err", err)
	}
	m.log.Info("browser session closed", "session", id)
	return nil
}

// CloseAll closes every live session (server shutdown path).
func (m *Manager) CloseAll(_ context.Context) {
	m.mu.Lock()
	all := m.sessions
	m.sessions = map[string]*liveSession{}
	m.mu.Unlock()
	for id, ls := range all { //nolint:maprange // order irrelevant for teardown
		ls.mu.Lock()
		if !ls.closed {
			ls.closed = true
			if err := ls.drv.Close(); err != nil {
				m.log.Warn("browser session close error", "session", id, "err", err)
			}
		}
		ls.mu.Unlock()
	}
}

// StartReaper reaps idle sessions in the background until ctx ends. The lazy
// expiry in Do/Open already guarantees correct errors; the reaper only bounds
// how long an abandoned CDP tab stays alive.
func (m *Manager) StartReaper(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = m.ttl / 2
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				m.Reap()
			}
		}
	}()
}

// Reap closes all sessions idle for at least the TTL.
func (m *Manager) Reap() {
	m.mu.Lock()
	m.reapLocked(m.now())
	m.mu.Unlock()
}

// reapLocked expires idle sessions. Driver.Close is executed outside the lock.
func (m *Manager) reapLocked(now time.Time) {
	var expired []*liveSession
	var ids []string
	for id, ls := range m.sessions {
		if now.Sub(ls.lastActive) >= m.ttl {
			delete(m.sessions, id)
			m.putTombstoneLocked(id, tombstone{at: now, reason: fmt.Sprintf("expired after %s idle", m.ttl)})
			expired = append(expired, ls)
			ids = append(ids, id)
		}
	}
	if len(expired) > 0 {
		sort.Strings(ids)
		m.log.Info("browser sessions expired", "sessions", strings.Join(ids, ","), "ttl", m.ttl)
	}
	// Close detached from the map; errors are logged, never propagated — the
	// sessions are already unreachable by clients at this point.
	for _, ls := range expired {
		closeDetached(ls.drv, m.log)
	}
}

// goneErrorLocked builds the explicit error for a missing session. Caller holds m.mu.
func (m *Manager) goneErrorLocked(id string) error {
	if t, ok := m.tombstones[id]; ok {
		return fmt.Errorf("%w: session %q %s at %s",
			ErrSessionGone, id, t.reason, t.at.UTC().Format(time.RFC3339))
	}
	return fmt.Errorf("%w: session %q was never opened on this server (call open first)",
		ErrSessionGone, id)
}

// putTombstoneLocked records why a session is gone, evicting oldest entries past
// the cap. Caller holds m.mu.
func (m *Manager) putTombstoneLocked(id string, t tombstone) {
	m.tombstones[id] = t
	if len(m.tombstones) <= maxTombstones {
		return
	}
	// Evict the oldest half to amortise the sort cost.
	type ent struct {
		id string
		at time.Time
	}
	ents := make([]ent, 0, len(m.tombstones))
	for k, v := range m.tombstones {
		ents = append(ents, ent{k, v.at})
	}
	sort.Slice(ents, func(i, j int) bool { return ents[i].at.Before(ents[j].at) })
	for _, e := range ents[:len(ents)/2] {
		delete(m.tombstones, e.id)
	}
}

// closeDetached closes a driver nobody can reach through the map anymore.
func closeDetached(drv Driver, log *slog.Logger) {
	if err := drv.Close(); err != nil {
		log.Warn("browser session close error (detached)", "err", err)
	}
}

// ValidateSessionID rejects ids unsafe as workspace path segments or map keys.
func ValidateSessionID(id string) error {
	if id == "" {
		return fmt.Errorf("%w: empty", ErrInvalidSessionID)
	}
	if len(id) > 128 {
		return fmt.Errorf("%w: longer than 128 bytes", ErrInvalidSessionID)
	}
	if id == "." || id == ".." || strings.ContainsAny(id, `/\:*?"<>|`) {
		return fmt.Errorf("%w: %q contains forbidden characters", ErrInvalidSessionID, id)
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '-', r == '_', r == '.':
		default:
			return fmt.Errorf("%w: %q contains forbidden characters", ErrInvalidSessionID, id)
		}
	}
	return nil
}
