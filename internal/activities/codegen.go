package activities

import (
	"context"
	"fmt"
	"path"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// ---------------------------------------------------------------------------
// STUB — WP-5 replaces Codegen/Deploy.
//
// Codegen contract (settled design decisions, do not relitigate):
//   - run headless Codex CLI (custom OpenAI-compatible provider from cfg.LLM*)
//     inside a Docker container against the run's workspace copy of
//     scaffold/landing (WP-5 owns the scaffold template repo);
//   - workspace = f.RunWorkspace(in.RunID), pre-created as a copy of the
//     scaffold; regeneration rounds overwrite it (bounded by workflow counter);
//   - MUST send activity.RecordHeartbeat(ctx, progress) every 10–15 s
//     (LongActivityOptions sets HeartbeatTimeout=30s — architecture-review B2);
//   - artifact is static HTML/CSS/JS only, no build step;
//   - FileRefs describe paths RELATIVE to the run workspace; bytes stay on disk.
//
// Deploy contract:
//   - serve <workspace>/artifact dir under cfg.DeployBase + runID + "/"
//     (static server on cfg.DeployStaticAddr, sandbox network, no internet);
//   - idempotent for the same (run_id, attempt): re-deploy replaces the dir.
// ---------------------------------------------------------------------------

// Codegen generates the static artifact. STUB: references to a pre-baked path,
// nothing is actually written.
func (f *Forge) Codegen(_ context.Context, in domain.CodegenInput) (domain.CodegenResult, error) {
	f.log.Warn("STUB(WP-5) Codegen — no real codegen ran", "run", in.RunID)
	return domain.CodegenResult{
		Artifact: domain.FileRef{
			RelPath: "artifact",
			Kind:    "artifact-dir",
		},
		Entry: domain.FileRef{
			RelPath:  path.Join("artifact", "index.html"),
			Kind:     "file",
			MimeType: "text/html",
		},
		Cost: domain.Cost{Estimated: true},
	}, nil
}

// Deploy serves the artifact. STUB: URL only, no server side effects.
func (f *Forge) Deploy(_ context.Context, in domain.DeployInput) (domain.DeployResult, error) {
	f.log.Warn("STUB(WP-5) Deploy — nothing is being served", "run", in.RunID)
	return domain.DeployResult{
		BaseURL: fmt.Sprintf("%s%s/", trimSlash(f.deps.Cfg.DeployBase), in.RunID),
		RootDir: f.RunWorkspace(in.RunID),
	}, nil
}

func trimSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}
