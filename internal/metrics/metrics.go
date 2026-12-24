// Package metrics owns Forge Prometheus surface: canonical metric names and
// the /metrics HTTP endpoint. WP-8 adds the activity interceptor that fills
// stage histograms/counters; wiring an interceptor into worker.Options is the
// only change expected outside this package.
package metrics

import (
	"log/slog"
	"net/http"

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
