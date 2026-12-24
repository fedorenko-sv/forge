// Package metrics owns Forge Prometheus surface: canonical metric names and
// the /metrics HTTP endpoint, plus the worker interceptor that fills the
// stage histograms/counters and writes exact attempt numbers to the registry.
// Wiring the interceptor into worker.Options is the only change expected
// outside this package (cmd/worker/main.go, WP-8 exception).
package metrics

import (
	"log/slog"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Canonical metric names (WP-8 registers exactly these; README quotes them).
const (
	StageDuration = "forge_stage_duration_seconds" // labels: stage, status
	StageAttempts = "forge_stage_attempts_total"   // labels: stage
	StageTokens   = "forge_llm_tokens_total"       // labels: stage, direction(in|out), estimated
	RunCostRubles = "forge_run_cost_rubles"        // summary; labels: task_kind
	RunTotal      = "forge_runs_total"             // labels: status
)

// stageBuckets: stages range from sub-second stubs to 15-minute codegen/QA
// (StartToClose), so the default buckets (<=10s) are useless here.
var stageBuckets = []float64{0.25, 0.5, 1, 2.5, 5, 10, 20, 40, 60, 120, 240, 480, 900}

// Collectors live on the default registerer so metrics.Serve exposes them
// without extra plumbing. Tests gather from prometheus.DefaultGatherer and
// use per-test unique stage labels / before-after deltas (see interceptor_test).
var (
	stageDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    StageDuration,
		Help:    "Duration of one activity attempt, by stage and terminal status.",
		Buckets: stageBuckets,
	}, []string{"stage", "status"})

	stageAttempts = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: StageAttempts,
		Help: "Activity attempts executed, by stage (retries included).",
	}, []string{"stage"})

	llmTokens = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: StageTokens,
		Help: "LLM tokens consumed by stage results (estimated=true when the provider omitted usage).",
	}, []string{"stage", "direction", "estimated"})

	runCost = promauto.NewSummaryVec(prometheus.SummaryOpts{
		Name:       RunCostRubles,
		Help:       "Total ruble cost of a finished run, by task kind.",
		Objectives: map[float64]float64{0.5: 0.05, 0.9: 0.01, 0.99: 0.001},
		MaxAge:     0,
	}, []string{"task_kind"})

	runsTotal = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: RunTotal,
		Help: "Finished pipeline runs by terminal status.",
	}, []string{"status"})
)

// Serve exposes the default Prometheus registry on addr (worker binary calls
// this; addr from config.MetricsAddr). Blocks; run in a goroutine.
func Serve(addr string, log *slog.Logger) error {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	log.Info("metrics server listening", "addr", addr)
	return http.ListenAndServe(addr, mux)
}
