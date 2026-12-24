// Package report rebuilds the full run report from Temporal history + the
// workspace disk (screenshots resolved from domain.FileRef, never payloads —
// architecture-review B1). The web handlers live in cmd/webui (WP-8 files):
// GET /runs/{run_id} renders this Report, GET /files/{run_id}/{rel} serves
// the Media URLs.
package report

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"sync"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	historypb "go.temporal.io/api/history/v1"
	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/config"
)

// Report is the materialized run report document.
type Report struct {
	RunID   string `json:"run_id"`
	Status  string `json:"status"` // run status: running/done/failed/... (from RunOutcome or workflow state)
	TaskID  string `json:"task_id,omitempty"`
	Kind    string `json:"kind,omitempty"`
	Brief   string `json:"brief,omitempty"`
	BaseURL string `json:"base_url,omitempty"` // deployed artifact URL (from Deploy stage output)

	// CostRubles / tokens when the workflow produced a RunOutcome result.
	CostRubles  float64 `json:"cost_rubles,omitempty"`
	TokensIn    int64   `json:"tokens_in,omitempty"`
	TokensOut   int64   `json:"tokens_out,omitempty"`
	Estimated   bool    `json:"cost_estimated,omitempty"`
	AutoRegens  int     `json:"auto_regens_used,omitempty"`
	RejectRound int     `json:"reject_rounds,omitempty"`

	History []StageSection `json:"history"`
	// ErrorNote: terminal workflow failure message (infra failure runs).
	ErrorNote string `json:"error_note,omitempty"`
	// Media maps FileRef.RelPath → served URL under the web UI
	// (/files/<run_id>/<rel>); bytes stay on disk (B1).
	Media map[string]string `json:"media"`
	// Outcome is the raw terminal RunOutcome JSON (when the run completed).
	Outcome map[string]any `json:"outcome,omitempty"`

	GeneratedAt time.Time `json:"generated_at"`
}

// StageSection is one stage execution's entry in the report. One entry per
// activity *schedule* — a QA-triggered codegen regeneration therefore appears
// as a second Codegen section, which is exactly what the report should show.
type StageSection struct {
	Stage   string `json:"stage"`
	Status  string `json:"status"` // scheduled|running|succeeded|failed|cancelled|timed_out
	Summary string `json:"summary"`

	Attempts      int        `json:"attempts"` // ACTIVITY_TASK_STARTED count (exact, incl. retries)
	ScheduledAt   *time.Time `json:"scheduled_at,omitempty"`
	StartedAt     *time.Time `json:"started_at,omitempty"`      // first attempt
	LastStartedAt *time.Time `json:"last_started_at,omitempty"` // final attempt
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
	// DurationSeconds: execution time of the successful (final) attempt,
	// completed - started. History EventTime is server (wall) clock, matching
	// the interceptor rows; workflow-code StageRun rows use workflow time.
	DurationSeconds float64        `json:"duration_seconds,omitempty"`
	Error           string         `json:"error,omitempty"`
	Media           []string       `json:"media,omitempty"` // rel_paths found in Output
	Input           map[string]any `json:"input,omitempty"`
	Output          map[string]any `json:"output,omitempty"`
}

// Builder assembles a report for a run id.
type Builder interface {
	Build(ctx context.Context, runID string) (*Report, error)
}

// HistoryClient is the slice of client.Client the builder needs (mockable).
type HistoryClient interface {
	GetWorkflowHistory(ctx context.Context, workflowID, runID string, isLongPoll bool, filterType enumspb.HistoryEventFilterType) client.HistoryEventIterator
}

// TemporalBuilder fetches history from Temporal and parses it (BuildFromEvents).
type TemporalBuilder struct {
	c   HistoryClient
	log *slog.Logger
}

// compile-time check.
var _ Builder = (*TemporalBuilder)(nil)

// NewTemporalBuilder wires the report builder to a live Temporal client.
func NewTemporalBuilder(c HistoryClient, log *slog.Logger) *TemporalBuilder {
	if log == nil {
		log = slog.Default()
	}
	return &TemporalBuilder{c: c, log: log}
}

// Build implements Builder: full history of the execution. NOTE: this
// Temporal build returns only the terminal event under the CLOSE_EVENT
// filter, so request ALL_EVENT (verified live against the compose server;
// the workflow history stays small by contract — B1 payload budgets).
func (b *TemporalBuilder) Build(ctx context.Context, runID string) (*Report, error) {
	it := b.c.GetWorkflowHistory(ctx, runID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	var events []*historypb.HistoryEvent
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			return nil, fmt.Errorf("read history of %s: %w", runID, err)
		}
		events = append(events, ev)
	}
	rep, err := BuildFromEvents(runID, events)
	if err != nil {
		return nil, err
	}
	b.log.Debug("report built", "run", runID, "stages", len(rep.History), "media", len(rep.Media))
	return rep, nil
}

// StubBuilder is the frozen cmd/webui/main.go's default construction. As of
// WP-8 it is a real builder: it lazily dials Temporal from env config once per
// process. Prefer NewTemporalBuilder with the app's existing client.
type StubBuilder struct{}

var (
	stubOnce sync.Once
	stubB    *TemporalBuilder
	stubErr  error
)

// Build implements Builder (lazy shared client from config.Load()).
func (StubBuilder) Build(ctx context.Context, runID string) (*Report, error) {
	stubOnce.Do(func() {
		cfg := config.Load()
		c, err := client.Dial(client.Options{HostPort: cfg.TemporalAddress, Namespace: cfg.TemporalNS})
		if err != nil {
			stubErr = fmt.Errorf("report: dial temporal: %w", err)
			return
		}
		stubB = NewTemporalBuilder(c, slog.New(slog.NewTextHandler(os.Stderr, nil)))
	})
	if stubErr != nil {
		return nil, stubErr
	}
	return stubB.Build(ctx, runID)
}
