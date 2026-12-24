// Package report rebuilds the full run report from Temporal history + the
// workspace disk (screenshots resolved from domain.FileRef, never payloads).
// WP-8 implements the builder; webui handler lives in cmd/webui (WP-8 file).
package report

import (
	"context"
)

// Report is the materialized run report document.
type Report struct {
	RunID   string         `json:"run_id"`
	History []StageSection `json:"history"`
	// Media maps FileRef.RelPath → served URL under the web UI.
	Media map[string]string `json:"media"`
}

// StageSection is one stage's entry in the report.
type StageSection struct {
	Stage   string `json:"stage"`
	Status  string `json:"status"`
	Summary string `json:"summary"`
	// Input/Output are the decoded JSON contracts from history events.
	Input  map[string]any `json:"input,omitempty"`
	Output map[string]any `json:"output,omitempty"`
}

// Builder assembles a report for a run id.
type Builder interface {
	Build(ctx context.Context, runID string) (*Report, error)
}

// StubBuilder is the WP-8 placeholder.
type StubBuilder struct{}

// Build implements Builder.
func (StubBuilder) Build(_ context.Context, _ string) (*Report, error) {
	panic("WP-8 implements report.Builder — see docs/PLAN.md")
}
