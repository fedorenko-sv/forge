package activities

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"go.temporal.io/sdk/activity"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/sandbox"
)

// ---------------------------------------------------------------------------
// WP-5 implementation: Codegen + Deploy.
//
// Codegen: prepare(run) = fresh scaffold copy at <workspace>/<run>/artifact,
// then one runner attempt (real Codex CLI in Docker, or the deterministic
// fake under FORGE_CODEGEN_FAKE=1) editing that dir in place. Heartbeats are
// emitted every sandbox.DefaultHeartbeatInterval (12 s, inside the mandated
// 10–15 s band) with file-count progress (architecture-review B2). Retries
// and the 15 m StartToClose belong to the workflow, not here.
//
// Deploy: lazy-starts the process-singleton static server on
// cfg.DeployStaticAddr (cmd/worker/main.go is frozen — nothing at boot) and
// returns BaseURL cfg.DeployBase + "<run_id>/". Idempotent: the server roots
// at the workspace root, so a regeneration (new artifact files on disk) is
// automatically visible on the same URL.
// ---------------------------------------------------------------------------

// Codegen generates the static HTML/CSS/JS artifact for a run.
func (f *Forge) Codegen(ctx context.Context, in domain.CodegenInput) (domain.CodegenResult, error) {
	ws, err := f.sandboxWorkspace()
	if err != nil {
		return domain.CodegenResult{}, err
	}
	artDir, err := ws.Prepare(in.RunID)
	if err != nil {
		return domain.CodegenResult{}, fmt.Errorf("codegen prepare: %w", err)
	}
	f.log.Info("codegen workspace prepared", "run", in.RunID, "artifact", artDir)

	runner := f.codegenRunner()
	req := sandbox.RunRequest{
		RunID:       in.RunID,
		RunDir:      filepath.Clean(f.runWorkspace(in.RunID)),
		ArtifactDir: artDir,
		// CodegenInput carries no Task brief; the approved spec summary is
		// the authoritative "what to build" projection for this stage.
		Brief:       in.Spec.Summary,
		SpecSummary: in.Spec.Summary,
		Feedback:    in.Feedback,
	}

	res, err := sandbox.RunWithHeartbeats(ctx, sandbox.DefaultHeartbeatInterval, artDir,
		func(details any) { recordHeartbeat(ctx, details) },
		func(ctx context.Context) (sandbox.RunResult, error) { return runner.Run(ctx, req) })
	if err != nil {
		return domain.CodegenResult{}, fmt.Errorf("codegen runner %s: %w", runner.Name(), err)
	}
	f.log.Info("codegen finished", "run", in.RunID, "runner", res.RunnerName,
		"changed_files", len(res.ChangedFiles))

	runWS := filepath.Clean(f.runWorkspace(in.RunID))
	artifact, err := sandbox.DirRef(runWS, "artifact")
	if err != nil {
		return domain.CodegenResult{}, fmt.Errorf("codegen artifact ref: %w", err)
	}
	entry, err := sandbox.FileRef(runWS, "artifact/index.html")
	if err != nil {
		return domain.CodegenResult{}, fmt.Errorf("codegen entry ref: %w", err)
	}
	out := domain.CodegenResult{Artifact: artifact, Entry: entry}
	if res.LogRelPath != "" {
		if lr, lerr := sandbox.FileRef(runWS, res.LogRelPath); lerr == nil {
			lr.Kind = "log"
			out.LogRef = &lr
		}
	}
	// Tokens are unknowable here (agent-side spend); mark estimated so the
	// run report never presents codegen cost as exact (design R7 honesty).
	out.Cost = domain.Cost{Estimated: true}
	if err := out.Validate(); err != nil {
		return domain.CodegenResult{}, err
	}
	return out, nil
}

// Deploy serves <workspace>/<run>/artifact under cfg.DeployBase + runID.
func (f *Forge) Deploy(ctx context.Context, in domain.DeployInput) (domain.DeployResult, error) {
	if err := sandbox.SafeRunID(in.RunID); err != nil {
		return domain.DeployResult{}, err
	}
	// Fail early on a missing artifact instead of serving 404s to QA.
	ws, werr := f.sandboxWorkspace()
	if werr != nil {
		return domain.DeployResult{}, werr
	}
	dir, derr := ws.ArtifactDir(in.RunID)
	if derr != nil {
		return domain.DeployResult{}, derr
	}
	if info, serr := os.Stat(filepath.Join(dir, "index.html")); serr != nil || !info.Mode().IsRegular() {
		return domain.DeployResult{}, fmt.Errorf("deploy: artifact %s/index.html missing — run Codegen first", dir)
	}
	if _, err := sandbox.EnsureStaticServer(f.deps.Cfg.DeployStaticAddr, f.deps.Cfg.WorkspaceRoot); err != nil {
		return domain.DeployResult{}, err
	}
	res := domain.DeployResult{
		BaseURL: fmt.Sprintf("%s/%s/", trimSlash(f.deps.Cfg.DeployBase), in.RunID),
		RootDir: dir,
	}
	if err := res.Validate(); err != nil {
		return domain.DeployResult{}, err
	}
	recordHeartbeat(ctx, map[string]any{"deployed": res.BaseURL})
	f.log.Info("artifact deployed", "run", in.RunID, "url", res.BaseURL, "root", res.RootDir)
	return res, nil
}

// sandboxWorkspace resolves the workspace + scaffold locations for this
// worker process. Scaffold dir knob FORGE_SCAFFOLD_DIR lives here because
// config.Config is frozen (env map extension requires the architect).
func (f *Forge) sandboxWorkspace() (*sandbox.Workspace, error) {
	scaffold := sandbox.DefaultScaffoldDir()
	if scaffold == "" {
		return nil, fmt.Errorf("codegen: scaffold template dir not found (set FORGE_SCAFFOLD_DIR or run from the repo)")
	}
	return sandbox.NewWorkspace(f.deps.Cfg.WorkspaceRoot, scaffold), nil
}

// codegenRunner picks the runner implementation from the environment:
// FORGE_CODEGEN_FAKE=1 → deterministic fake (e2e/CI without Codex),
// otherwise the real Docker+Codex runner configured from cfg.LLM*.
func (f *Forge) codegenRunner() sandbox.Runner {
	if os.Getenv("FORGE_CODEGEN_FAKE") == "1" {
		r := sandbox.NewFakeRunner()
		// FORGE_CODEGEN_FAKE_DELAY stretches the fake run so demos can kill
		// the worker mid-codegen (B2 kill-demo, used by WP-9 e2e).
		if v := os.Getenv("FORGE_CODEGEN_FAKE_DELAY"); v != "" {
			if d, err := time.ParseDuration(v); err == nil && d > 0 {
				r.Delay = d
			}
		}
		return r
	}
	return sandbox.NewCodexRunner(sandbox.CodexConfigFromEnv(
		f.deps.Cfg.LLMBaseURL, f.deps.Cfg.LLMModel, f.deps.Cfg.LLMAPIKey))
}

// recordHeartbeat reports progress for long activities (B2). SDK v1.53
// panics from activity.* helpers outside an activity context (verified in
// internal_activity.go: getActivityOutboundInterceptor), so a plain ctx from
// unit tests / direct smokes is absorbed here instead of killing the beat
// goroutine.
func recordHeartbeat(ctx context.Context, details any) {
	defer func() { _ = recover() }()
	activity.RecordHeartbeat(ctx, details)
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}
