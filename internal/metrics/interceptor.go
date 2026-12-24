package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/interceptor"
	"go.temporal.io/sdk/workflow"

	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/registry"
)

// Interceptors observes every activity and workflow execution on the worker:
// Prometheus counters/histograms plus exact per-attempt StageRun rows in the
// registry (activity.GetInfo().Attempt — invisible to workflow code, see the
// runStage comment in internal/orchestrator/workflow.go).
//
// Timing note (docs/PLAN.md "Риски плана"): StageRun rows written here carry
// WALL-CLOCK timestamps; StageRun rows written by the workflow carry Temporal
// workflow-clock timestamps. The run report prefers these interceptor rows
// where available (they bracket real execution).
type Interceptors struct {
	log *slog.Logger
	reg registry.Registry

	// countOnce dedupes run-level counters: the workflow interceptor re-runs
	// on replay and would otherwise recount the same completion per decision
	// task. Key: runID|status. Bounded per worker process; a worker restart
	// may recount a run completed before the restart (accepted approximation).
	mu        sync.Mutex
	countOnce map[string]bool
}

// New builds the interceptor set over an explicit registry.
func New(reg registry.Registry, log *slog.Logger) *Interceptors {
	if reg == nil {
		reg = registry.NewMem()
	}
	if log == nil {
		log = slog.Default()
	}
	return &Interceptors{log: log, reg: reg, countOnce: map[string]bool{}}
}

// closer is satisfied by *registry.PostgresRegistry.
type closer interface{ Close() }

// ForWorker builds the interceptor set from config: Postgres registry when
// DATABASE_URL is set (same projection the activities write to), in-memory
// otherwise (dev/test). The returned func releases resources; defer it.
func ForWorker(cfg *config.Config, log *slog.Logger) (*Interceptors, func()) {
	var reg registry.Registry = registry.NewMem()
	if cfg.DatabaseURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		pg, err := registry.NewPostgres(ctx, cfg.DatabaseURL)
		if err != nil {
			log.Warn("DATABASE_URL set but postgres registry unavailable, using in-memory registry for interceptor stage rows", "err", err)
		} else {
			reg = pg
		}
	} else {
		log.Info("DATABASE_URL unset: interceptor stage rows go to the in-memory registry")
	}
	ic := New(reg, log)
	return ic, func() {
		if c, ok := reg.(closer); ok {
			c.Close()
		}
	}
}

// WorkerInterceptors returns the Temporal worker interceptor chain to put in
// worker.Options.Interceptors (metrics first; tracing tracers append after).
func (i *Interceptors) WorkerInterceptors() []interceptor.WorkerInterceptor {
	return []interceptor.WorkerInterceptor{&workerInterceptor{ic: i}}
}

// workerInterceptor bundles activity + workflow inbound interception in one
// object so both see the same dedupe state.
type workerInterceptor struct {
	interceptor.Interceptor // SDK base: default no-op for untouched hooks
	ic                      *Interceptors
}

func (w *workerInterceptor) InterceptActivity(_ context.Context, next interceptor.ActivityInboundInterceptor) interceptor.ActivityInboundInterceptor {
	return &activityIn{ActivityInboundInterceptor: next, ic: w.ic}
}

func (w *workerInterceptor) InterceptWorkflow(_ workflow.Context, next interceptor.WorkflowInboundInterceptor) interceptor.WorkflowInboundInterceptor {
	return &workflowIn{WorkflowInboundInterceptor: next, ic: w.ic}
}

// ---- activity side ---------------------------------------------------------

type activityIn struct {
	interceptor.ActivityInboundInterceptor
	ic *Interceptors
}

func (a *activityIn) ExecuteActivity(ctx context.Context, in *interceptor.ExecuteActivityInput) (any, error) {
	start := time.Now()
	info := activity.GetInfo(ctx)
	res, err := a.ActivityInboundInterceptor.ExecuteActivity(ctx, in)
	end := time.Now()

	stage := info.ActivityType.Name
	status := "succeeded"
	if err != nil {
		status = "failed"
	}
	stageDuration.WithLabelValues(stage, status).Observe(end.Sub(start).Seconds())
	stageAttempts.WithLabelValues(stage).Inc()

	cost, hasCost := extractCost(res)
	if hasCost {
		addTokens(stage, cost)
	}
	a.ic.putStageRun(ctx, domain.StageRun{
		RunID:     info.WorkflowExecution.ID,
		Stage:     stage,
		Attempt:   int(info.Attempt),
		Status:    domain.StageStatus(status),
		Error:     errString(err),
		StartedAt: start,
		EndedAt:   end,
	})
	return res, err
}

func (i *Interceptors) putStageRun(ctx context.Context, sr domain.StageRun) {
	// The activity ctx is already cancelled when the activity failed via
	// ctx cancellation — write with a detached short-deadline ctx.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := i.reg.PutStageRun(cctx, sr); err != nil {
		i.log.Warn("registry PutStageRun failed", "run", sr.RunID, "stage", sr.Stage, "attempt", sr.Attempt, "err", err)
	}
}

// ---- workflow side ---------------------------------------------------------

type workflowIn struct {
	interceptor.WorkflowInboundInterceptor
	ic *Interceptors
}

func (w *workflowIn) ExecuteWorkflow(ctx workflow.Context, in *interceptor.ExecuteWorkflowInput) (any, error) {
	res, err := w.WorkflowInboundInterceptor.ExecuteWorkflow(ctx, in)
	kind := taskKind(in.Args)
	runID := "unknown"
	if wi, ok := tryWorkflowInfo(ctx); ok {
		runID = wi.WorkflowExecution.ID
	}
	if err != nil {
		w.ic.countRun(runID, "failed", kind, domain.Cost{})
		return res, err
	}
	if oc, ok := asRunOutcome(res); ok {
		w.ic.countRun(runID, string(oc.Status), kind, oc.Cost)
	}
	return res, err
}

// tryWorkflowInfo guards against non-workflow contexts in unit tests
// (workflow.GetInfo panics off a workflow environment).
func tryWorkflowInfo(ctx workflow.Context) (wi *workflow.Info, ok bool) {
	defer func() {
		if recover() != nil {
			wi, ok = nil, false
		}
	}()
	return workflow.GetInfo(ctx), true
}

func (i *Interceptors) countRun(runID, status, kind string, cost domain.Cost) {
	key := runID + "|" + status
	i.mu.Lock()
	seen := i.countOnce[key]
	i.countOnce[key] = true
	i.mu.Unlock()
	if seen {
		return // replay re-computed the same completion; count once per process
	}
	runsTotal.WithLabelValues(status).Inc()
	if kind == "" {
		kind = "unknown"
	}
	runCost.WithLabelValues(kind).Observe(cost.Rubles)
}

// ---- result inspection ------------------------------------------------------

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// extractCost pulls domain.Cost out of a stage result. Typed switch for the
// known contracts, generic JSON probe as fallback (stub/mock results, future
// stage types).
func extractCost(res any) (domain.Cost, bool) {
	switch t := res.(type) {
	case domain.ScoreResult:
		return t.Cost, true
	case *domain.ScoreResult:
		return t.Cost, true
	case domain.PlanResult:
		return t.Cost, true
	case *domain.PlanResult:
		return t.Cost, true
	case domain.SpecResult:
		return t.Cost, true
	case *domain.SpecResult:
		return t.Cost, true
	case domain.CodegenResult:
		return t.Cost, true
	case *domain.CodegenResult:
		return t.Cost, true
	case domain.QAReport:
		return t.Verdict.Cost, true
	case *domain.QAReport:
		return t.Verdict.Cost, true
	}
	var probe struct {
		Cost    *domain.Cost `json:"cost"`
		Verdict struct {
			Cost *domain.Cost `json:"cost"`
		} `json:"verdict"`
	}
	b, err := json.Marshal(res)
	if err != nil {
		return domain.Cost{}, false
	}
	if err := json.Unmarshal(b, &probe); err != nil {
		return domain.Cost{}, false
	}
	if probe.Cost != nil {
		return *probe.Cost, true
	}
	if probe.Verdict.Cost != nil {
		return *probe.Verdict.Cost, true
	}
	return domain.Cost{}, false
}

func addTokens(stage string, c domain.Cost) {
	est := fmt.Sprintf("%t", c.Estimated)
	if c.TokensIn > 0 {
		llmTokens.WithLabelValues(stage, "in", est).Add(float64(c.TokensIn))
	}
	if c.TokensOut > 0 {
		llmTokens.WithLabelValues(stage, "out", est).Add(float64(c.TokensOut))
	}
}

func taskKind(args []any) string {
	for _, a := range args {
		switch in := a.(type) {
		case domain.WorkflowInput:
			return in.Task.Kind
		case *domain.WorkflowInput:
			return in.Task.Kind
		}
	}
	return "unknown"
}

func asRunOutcome(res any) (domain.RunOutcome, bool) {
	switch t := res.(type) {
	case domain.RunOutcome:
		return t, true
	case *domain.RunOutcome:
		return *t, true
	}
	// The worker hands the typed value to inbound interceptors, but stay
	// tolerant of a JSON shape (e.g. workflows wrapping the outcome).
	b, err := json.Marshal(res)
	if err != nil {
		return domain.RunOutcome{}, false
	}
	var oc domain.RunOutcome
	if err := json.Unmarshal(b, &oc); err != nil || oc.Status == "" {
		return domain.RunOutcome{}, false
	}
	return oc, true
}
