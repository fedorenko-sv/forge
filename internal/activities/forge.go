// Package activities holds worker-side stage implementations. Every method
// here runs INSIDE a Temporal activity attempt: side effects are allowed,
// retries/timeouts are the workflow's job (see orchestrator package).
//
// File ownership (docs/PLAN.md — replace the canned stubs, keep signatures):
//
//	text.go     Score/Plan/Spec        → WP-3
//	codegen.go  Codegen/Deploy         → WP-5
//	qa.go       BrowserQA              → WP-6
//	notify.go   RequestApproval        → WP-7
package activities

import (
	"log/slog"
	"os"
	"path/filepath"

	"github.com/fedorenko-sv/forge/internal/approval"
	"github.com/fedorenko-sv/forge/internal/browser"
	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/llm"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
	"github.com/fedorenko-sv/forge/internal/registry"
)

// Deps wires every implementation into the worker binary.
type Deps struct {
	Cfg      *config.Config
	Chat     llm.Chat // stage LLM (WP-3 uses llm.Structured on top of it)
	Registry registry.Registry
	Queue    approval.Queue
	// Browser is the QA-side MCP client; nil until WP-6 (and only needed then).
	Browser browser.Client
}

// Forge implements orchestrator.Activities.
type Forge struct {
	deps Deps
	log  *slog.Logger
}

// compile-time contract check.
var _ orchestrator.Activities = (*Forge)(nil)

// New builds the activity set for worker registration.
func New(deps Deps, log *slog.Logger) *Forge {
	if deps.Registry == nil {
		deps.Registry = registry.NewMem()
	}
	if deps.Queue == nil {
		deps.Queue = approval.NewMem()
	}
	if deps.Chat == nil {
		// Wiring policy (opt-in, so unit tests never dial out): set
		// FORGE_LLM=openai plus LLM_BASE_URL/LLM_API_KEY to talk to a real
		// OpenAI-compatible gateway (MOST in prod, cmd/mockllm offline).
		// Otherwise keep the in-process stage mock so bare `go run` demos
		// need no services at all.
		if os.Getenv("FORGE_LLM") == "openai" && os.Getenv("LLM_BASE_URL") != "" {
			deps.Chat = &llm.OpenAIChat{BaseURL: os.Getenv("LLM_BASE_URL"), APIKey: os.Getenv("LLM_API_KEY")}
		} else {
			deps.Chat = llm.NewStageMock()
		}
	}
	if log == nil {
		log = slog.Default()
	}
	return &Forge{deps: deps, log: log}
}

// runWorkspace returns the on-disk workspace directory for a run
// (<WORKSPACE_ROOT>/<run_id>/). Artifact references (domain.FileRef.RelPath)
// are relative to this directory. Owned by WP-5 helpers; path contract frozen.
// Must stay UNEXPORTED: worker.RegisterActivity(*Forge) registers every
// exported method as an activity and rejects non-activity signatures.
func (f *Forge) runWorkspace(runID string) string {
	return filepath.Join(f.deps.Cfg.WorkspaceRoot, runID)
}
