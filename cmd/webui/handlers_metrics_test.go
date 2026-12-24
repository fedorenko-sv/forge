package main

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/fedorenko-sv/forge/internal/config"
)

const sampleExposition = `# HELP go_goroutines Number of goroutines.
# TYPE go_goroutines gauge
go_goroutines 42
# HELP forge_stage_duration_seconds Duration of one activity attempt, by stage and terminal status.
# TYPE forge_stage_duration_seconds histogram
forge_stage_duration_seconds_bucket{stage="Score",status="succeeded",le="0.25"} 0
forge_stage_duration_seconds_bucket{stage="Score",status="succeeded",le="+Inf"} 1
forge_stage_duration_seconds_sum{stage="Score",status="succeeded"} 0.42
forge_stage_duration_seconds_count{stage="Score",status="succeeded"} 1
# TYPE forge_stage_attempts_total counter
forge_stage_attempts_total{stage="Score"} 1
forge_llm_tokens_total{stage="Score",direction="in",estimated="true"} 300
forge_run_cost_rubles{task_kind="landing",quantile="0.5"} 3.9
forge_run_cost_rubles_count{task_kind="landing"} 1
forge_runs_total{status="done"} 1
`

func TestParseForgeMetrics(t *testing.T) {
	groups := parseForgeMetrics([]byte(sampleExposition))
	names := make([]string, 0, len(groups))
	for _, g := range groups {
		names = append(names, g.Name)
	}
	joined := strings.Join(names, ",")
	for _, want := range []string{"forge_stage_duration_seconds_count", "forge_stage_attempts_total", "forge_llm_tokens_total", "forge_runs_total"} {
		if !strings.Contains(joined, want) {
			t.Errorf("groups missing %q, got %s", want, joined)
		}
	}
	for _, g := range groups {
		if strings.HasSuffix(g.Name, "_bucket") {
			t.Errorf("buckets must be dropped, got family %s", g.Name)
		}
		if strings.HasPrefix(g.Name, "go_") {
			t.Errorf("non-forge family leaked: %s", g.Name)
		}
	}
	// RU help text for the canonical surface, value formatting.
	var runs *metricGroup
	for i := range groups {
		if groups[i].Name == "forge_runs_total" {
			runs = &groups[i]
		}
	}
	if runs == nil || runs.Rows[0].Value != "1" || !strings.Contains(runs.Rows[0].Labels, `status="done"`) {
		t.Errorf("runs_total rows = %+v", runs)
	}
}

func TestWorkerMetricsURL(t *testing.T) {
	if got := workerMetricsURL(":9102"); got != "http://localhost:9102/metrics" {
		t.Errorf("got %q", got)
	}
	if got := workerMetricsURL("127.0.0.1:9999"); got != "http://127.0.0.1:9999/metrics" {
		t.Errorf("got %q", got)
	}
}

func TestMetricsStatusPage_ScrapesWorker(t *testing.T) {
	worker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(sampleExposition))
	}))
	defer worker.Close()
	host := strings.TrimPrefix(worker.URL, "http://")

	a := &app{cfg: &config.Config{MetricsAddr: host}, log: slog.New(slog.DiscardHandler)}
	mux := http.NewServeMux()
	registerMetricsRoutes(mux, a)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics-status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("code = %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{"forge_runs_total", `status=&#34;done&#34;`, "forge_stage_duration_seconds_count"} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}

	// raw passthrough
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics-raw", nil))
	if !strings.Contains(rec.Body.String(), "forge_runs_total") {
		t.Error("raw passthrough missing series")
	}
}

func TestMetricsStatusPage_WorkerDown(t *testing.T) {
	a := &app{cfg: &config.Config{MetricsAddr: "127.0.0.1:1"}, log: slog.New(slog.DiscardHandler)}
	mux := http.NewServeMux()
	registerMetricsRoutes(mux, a)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics-status", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "недоступен") {
		t.Errorf("down-state not rendered: code=%d", rec.Code)
	}
}
