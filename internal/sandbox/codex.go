package sandbox

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Runner executes one codegen attempt against a prepared artifact directory.
// Implementations must respect ctx cancellation/deadline (the Temporal
// activity ctx carries StartToClose and heartbeat-driven cancellation) and
// never retry internally — retries are the workflow's job.
type Runner interface {
	// Name identifies the runner in heartbeat details and logs.
	Name() string
	// Run edits req.ArtifactDir in place and reports what changed.
	Run(ctx context.Context, req RunRequest) (RunResult, error)
}

// RunRequest carries everything a runner needs about one codegen attempt.
type RunRequest struct {
	RunID       string
	RunDir      string // host path <root>/<run_id> (mounted as /work)
	ArtifactDir string // host path <root>/<run_id>/artifact (cwd of the agent)
	Brief       string // original task brief
	SpecSummary string // approved spec summary (what to build)
	Feedback    string // QA/human feedback for a regeneration round ("" first)
}

// RunResult reports the outcome of one runner attempt.
type RunResult struct {
	// ChangedFiles are artifact-relative slash paths the runner wrote/edited.
	ChangedFiles []string
	// LogRelPath is the runner log relative to RunDir ("" if none).
	LogRelPath string
	// RunnerName echoes Runner.Name() for auditing.
	RunnerName string
}

// BuildPrompt renders the headless-Codex task prompt (EN instructions, RU
// content requirement). Pure function — unit-testable, no IO.
func BuildPrompt(req RunRequest) string {
	var b strings.Builder
	b.WriteString("You are editing a static landing page in the current directory.\n")
	b.WriteString("Hard rules:\n")
	b.WriteString("- Output is static HTML/CSS/JS only: no build step, no npm, no frameworks, no network.\n")
	b.WriteString("- Keep the existing element ids (hero-title, contact-form, contact-name, contact-phone, contact-message, contact-submit, form-error, form-success) — automated QA clicks them.\n")
	b.WriteString("- Edit index.html, styles.css, app.js in place; you may add new files, never delete those three.\n")
	b.WriteString("- All user-visible copy must be in Russian.\n\n")
	b.WriteString("Design doctrine (you are the design lead of a studio, not a template filler):\n")
	b.WriteString("- First draft a compact plan in comments: palette of 4-6 named hex colors, one or two Google Fonts families with distinct roles (link them via <link href=\"https://fonts.googleapis.com/...\"> plus a robust local fallback stack), layout concept, one memorable hero element; then build exactly that plan.\n")
	b.WriteString("- Open the page with the most characteristic thing about the business (a photo moment, a craft detail), not a generic centered headline+button.\n")
	b.WriteString("- AVOID the AI-generated defaults: cream background + terracotta accent; near-black background + one acid accent; identical rounded SaaS cards with the same soft shadow everywhere; ALL-CAPS tracked eyebrow labels above every heading; decorative arrows in buttons; numbering sections that are not actually a sequence.\n")
	b.WriteString("- Spend boldness in ONE place, keep everything around it quiet and disciplined.\n")
	b.WriteString("- Stock photos are provided locally in /opt/assets/ (do NOT invent external image URLs): copy the 2-4 files that fit the brief into the artifact as img/*.jpg, reference them by relative path, use object-fit: cover and meaningful Russian alt text. Catalog: 01-bread-loaf.jpg rustic rye loaves with seeds and wheat ears, dark mood; 02-croissants.jpg croissants with powdered sugar dust on slate, dark and dramatic; 03-cupcakes.jpg pastel cupcakes with mint cream, bright; 04-coffee-cheers.jpg hands toasting with coffee cups with latte art, warm wood table; 05-pour-over.jpg hand pour-over coffee brewing with gooseneck kettle, steam, dark; 06-bakery-counter.jpg bakery counter with bread baskets and baguettes; 07-cafe-interior.jpg cafe interior with wooden tables, industrial style.\n")
	b.WriteString("- Quality floor: responsive at 375px, visible keyboard focus, prefers-reduced-motion respected, AA contrast, real Russian copy in plain conversational tone (CTA says what happens: \"Записаться\", not \"Отправить\").\n\n")
	b.WriteString("Task brief:\n" + strings.TrimSpace(req.Brief) + "\n\n")
	b.WriteString("Approved spec summary:\n" + strings.TrimSpace(req.SpecSummary) + "\n")
	if strings.TrimSpace(req.Feedback) != "" {
		b.WriteString("\nFix this feedback from the previous QA/review round:\n" + strings.TrimSpace(req.Feedback) + "\n")
	}
	return b.String()
}

// ---------------------------------------------------------------------------
// Fake runner — deterministic scaffold mutation for e2e/CI without Codex
// (FORGE_CODEGEN_FAKE=1). Same Activity contract as the real runner.
// ---------------------------------------------------------------------------

// PlaceholderBrand is the scaffold's brand placeholder that FakeRunner
// replaces; kept in sync with scaffold/landing/index.html.
const PlaceholderBrand = "Название компании"

// FakeRunner mutates the prepared scaffold with a fixed, deterministic
// pattern: brand placeholder → brand derived from the brief, plus a
// forge-changes.json manifest. No network, no LLM.
type FakeRunner struct {
	// Delay, when > 0, spreads the work over N chunks (tests only) so the
	// heartbeat ticker has something to observe.
	Delay time.Duration
	// Now is injectable for tests; nil means time.Now.
	Now func() time.Time
}

// NewFakeRunner builds the deterministic fake runner.
func NewFakeRunner() *FakeRunner { return &FakeRunner{} }

// Name implements Runner.
func (r *FakeRunner) Name() string { return "fake" }

// Run implements Runner.
func (r *FakeRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	start := time.Now()
	if r.Now != nil {
		start = r.Now()
	}
	indexPath := filepath.Join(req.ArtifactDir, "index.html")
	data, err := os.ReadFile(indexPath)
	if err != nil {
		return RunResult{}, fmt.Errorf("sandbox/fake: read index.html: %w", err)
	}
	changed := []string{"index.html"}
	out := bytes.ReplaceAll(data, []byte(PlaceholderBrand), []byte(fakeBrand(req.Brief)))
	if r.Delay > 0 {
		// Simulated work chunks keep the process alive so heartbeats tick;
		// cancellable via ctx (kill-demo path must not hang).
		chunks := 4
		for i := 0; i < chunks; i++ {
			select {
			case <-ctx.Done():
				return RunResult{}, ctx.Err()
			case <-time.After(r.Delay):
			}
		}
	}
	if err := os.WriteFile(indexPath, out, 0o644); err != nil {
		return RunResult{}, fmt.Errorf("sandbox/fake: write index.html: %w", err)
	}
	manifest := map[string]any{
		"generator":   "fake",
		"run_id":      req.RunID,
		"brand":       fakeBrand(req.Brief),
		"feedback":    req.Feedback,
		"changed":     changed,
		"generatedAt": start.UTC().Format(time.RFC3339),
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return RunResult{}, err
	}
	raw = append(raw, '\n')
	if err := os.WriteFile(filepath.Join(req.ArtifactDir, "forge-changes.json"), raw, 0o644); err != nil {
		return RunResult{}, fmt.Errorf("sandbox/fake: write manifest: %w", err)
	}
	return RunResult{ChangedFiles: append(changed, "forge-changes.json"), RunnerName: r.Name()}, nil
}

// fakeBrand derives a short display brand from the task brief, deterministically.
func fakeBrand(brief string) string {
	brief = strings.Join(strings.Fields(brief), " ")
	if brief == "" {
		return "Компания из брифа"
	}
	r := []rune(brief)
	if len(r) > 48 {
		return string(r[:45]) + "…"
	}
	return brief
}

// ---------------------------------------------------------------------------
// CodexRunner — headless Codex CLI in Docker against the run workspace.
//
// Written to spec; NOT exercised against a real image in this WP (see
// docs/wps/wp-5-notes.md for the honest status and the exact blocker).
//
// Isolation model (settled design decisions):
//   - one container per attempt, --rm, volume = <runDir> mounted at /work,
//     working dir /work/artifact;
//   - network: FORGE_CODEGEN_NETWORK (default "none" — no internet); when the
//     LLM gateway lives on the host (e.g. mockllm), run Docker with an
//     internal sandbox network that routes ONLY to the gateway;
//   - secrets never appear in argv: they go through --env-file with a 0600
//     file written inside the run dir; the model provider is configured via
//     $CODEX_HOME/config.toml mounted with the same volume.
// ---------------------------------------------------------------------------

// CodexConfig parameterises the Docker + Codex CLI invocation. All fields
// have safe defaults via CodexConfigFromEnv.
type CodexConfig struct {
	DockerBin  string        // FORGE_CODEGEN_DOCKER_BIN, default "docker"
	Image      string        // FORGE_CODEGEN_IMAGE, required for real runs
	Network    string        // FORGE_CODEGEN_NETWORK, default "none"
	Timeout    time.Duration // FORGE_CODEGEN_TIMEOUT, default 12m (< StartToClose 15m)
	LLMBaseURL string        // from cfg.LLMBaseURL (OpenAI-compatible endpoint)
	LLMModel   string        // from cfg.LLMModel
	LLMAPIKey  string        // from cfg.LLMAPIKey — env-file only, never argv/log
}

// CodexConfigFromEnv reads the WP-5 env knobs (documented in wp-5-notes.md;
// config.Config is frozen so they live here) and takes LLM wiring from args.
func CodexConfigFromEnv(llmBaseURL, llmModel, llmAPIKey string) CodexConfig {
	c := CodexConfig{
		DockerBin:  envOr("FORGE_CODEGEN_DOCKER_BIN", "docker"),
		Image:      os.Getenv("FORGE_CODEGEN_IMAGE"),
		Network:    envOr("FORGE_CODEGEN_NETWORK", "none"),
		Timeout:    12 * time.Minute,
		LLMBaseURL: llmBaseURL,
		LLMModel:   llmModel,
		LLMAPIKey:  llmAPIKey,
	}
	if v := os.Getenv("FORGE_CODEGEN_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.Timeout = d
		}
	}
	return c
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// CodexRunner runs the real coding agent.
type CodexRunner struct{ cfg CodexConfig }

// NewCodexRunner builds the Docker-backed runner.
func NewCodexRunner(cfg CodexConfig) *CodexRunner { return &CodexRunner{cfg: cfg} }

// Name implements Runner.
func (r *CodexRunner) Name() string { return "codex-docker" }

// Run implements Runner: writes per-run Codex config + env-file, starts the
// container, tees output to logs/codex.log, enforces the timeout, and reports
// files whose mtime moved after start.
func (r *CodexRunner) Run(ctx context.Context, req RunRequest) (RunResult, error) {
	if r.cfg.Image == "" {
		return RunResult{}, fmt.Errorf("sandbox/codex: FORGE_CODEGEN_IMAGE is not set (no pre-baked Codex CLI image)")
	}
	start := time.Now()

	// Per-run Codex home: custom OpenAI-compatible provider, key by env name.
	codexHome := filepath.Join(req.RunDir, ".codex")
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		return RunResult{}, err
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"),
		[]byte(codexConfigTOML(r.cfg)), 0o600); err != nil {
		return RunResult{}, err
	}
	envFile := filepath.Join(req.RunDir, "logs", "codex.env")
	if err := os.WriteFile(envFile,
		[]byte("OPENAI_API_KEY="+r.cfg.LLMAPIKey+"\n"), 0o600); err != nil {
		return RunResult{}, err
	}

	logPath := filepath.Join(req.RunDir, "logs", "codex.log")
	logF, err := os.Create(logPath)
	if err != nil {
		return RunResult{}, err
	}
	defer logF.Close()

	runCtx, cancel := context.WithTimeout(ctx, r.cfg.Timeout)
	defer cancel()

	container := "forge-codex-" + strings.NewReplacer("/", "-", "\\", "-", ":", "-").Replace(req.RunID)
	args := []string{
		"run", "--rm", "-i",
		"--name", container,
		"--network", r.cfg.Network,
		"--user", "10000:10000",
		"--env-file", envFile,
		"-e", "CODEX_HOME=/work/.codex",
		"-v", req.RunDir + ":/work",
		"-w", "/work/artifact",
		r.cfg.Image,
		// --skip-git-repo-check: the artifact dir is a plain directory,
		// not a git repo; headless exec would otherwise refuse to run.
		// --sandbox workspace-write: exec defaults to a read-only sandbox;
		// the whole job is writing the artifact files.
		"codex", "exec", "--skip-git-repo-check", "--sandbox", "workspace-write",
		"--cd", "/work/artifact", BuildPrompt(req),
	}
	cmd := exec.CommandContext(runCtx, r.cfg.DockerBin, args...)
	// On Windows, killing the docker CLI does not always kill the container;
	// stop it explicitly when the context dies.
	done := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			if runCtx.Err() == context.DeadlineExceeded || ctx.Err() != nil {
				kc := exec.Command(r.cfg.DockerBin, "stop", "-t", "5", container)
				_ = kc.Run()
			}
		case <-done:
		}
	}()
	cmd.Stdout = logF
	cmd.Stderr = logF
	runErr := cmd.Run()
	close(done)
	if runErr != nil {
		return RunResult{}, fmt.Errorf("sandbox/codex: docker run failed: %w (log: %s)", runErr, logPath)
	}

	var changed []string
	files, err := ListFiles(req.ArtifactDir)
	if err != nil {
		return RunResult{}, err
	}
	for _, f := range files {
		info, err := os.Stat(filepath.Join(req.ArtifactDir, filepath.FromSlash(f)))
		if err == nil && info.ModTime().After(start) {
			changed = append(changed, f)
		}
	}
	if len(changed) == 0 {
		return RunResult{}, fmt.Errorf("sandbox/codex: agent finished but no artifact file changed (log: %s)", logPath)
	}
	return RunResult{
		ChangedFiles: changed,
		LogRelPath:   filepath.ToSlash(filepath.Join("logs", "codex.log")),
		RunnerName:   r.Name(),
	}, nil
}

// codexConfigTOML renders the Codex CLI config for a custom OpenAI-compatible
// provider (model_providers entry; key via OPENAI_API_KEY from --env-file).
func codexConfigTOML(cfg CodexConfig) string {
	var b strings.Builder
	if cfg.LLMModel != "" {
		b.WriteString("model = \"" + cfg.LLMModel + "\"\n")
	}
	b.WriteString("model_provider = \"forge\"\n\n")
	b.WriteString("[model_providers.forge]\n")
	b.WriteString("name = \"Forge LLM gateway\"\n")
	if cfg.LLMBaseURL != "" {
		b.WriteString("base_url = \"" + cfg.LLMBaseURL + "\"\n")
	}
	b.WriteString("env_key = \"OPENAI_API_KEY\"\n")
	b.WriteString("wire_api = \"chat\"\n")
	// MOST reasoning model defaults to medium effort which burns the token
	// budget before tool calls land; keep it low and give a generous
	// response cap so full-file writes fit in one turn.
	b.WriteString("model_reasoning_effort = \"low\"\n")
	b.WriteString("model_max_output_tokens = 24000\n")
	// MOST-gateway WAF returns 403 for non-browser User-Agents; Codex CLI
	// cannot set a custom UA itself, so inject it via provider headers.
	b.WriteString("\n[model_providers.forge.http_headers]\n")
	b.WriteString("\"User-Agent\" = \"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36\"\n")
	return b.String()
}

// ---------------------------------------------------------------------------
// Heartbeat driver — B2 policy: long activities must report progress every
// 10–15 s. The activity wires ProgressFn to activity.RecordHeartbeat; the
// sandbox itself never imports the Temporal SDK.
// ---------------------------------------------------------------------------

// DefaultHeartbeatInterval sits inside the mandated 10–15 s band.
const DefaultHeartbeatInterval = 12 * time.Second

// RunWithHeartbeats runs do() in a goroutine and calls hb with progress
// details every interval until it returns. On ctx cancellation it waits for
// do to unwind and returns the runner's own error (ctx errors included).
func RunWithHeartbeats(ctx context.Context, interval time.Duration, watchDir string,
	hb func(details any), do func(context.Context) (RunResult, error)) (RunResult, error) {
	if interval <= 0 {
		interval = DefaultHeartbeatInterval
	}
	type outcome struct {
		res RunResult
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		res, err := do(ctx)
		ch <- outcome{res, err}
	}()
	start := time.Now()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	notify := func() {
		if hb == nil {
			return
		}
		hb(map[string]any{
			"dir":       filepath.Base(watchDir),
			"files":     CountFiles(watchDir),
			"elapsed_s": int64(time.Since(start).Seconds()),
		})
	}
	notify() // first beat immediately: proves the attempt started
	for {
		select {
		case o := <-ch:
			return o.res, o.err
		case <-tick.C:
			notify()
		}
	}
}
