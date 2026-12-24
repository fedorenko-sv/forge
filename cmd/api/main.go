// Command api is the HTTP gateway: task intake + run listing + demo trigger.
//
// WP-1 owns this file (and internal/registry Postgres backend). Endpoints
// required by WP-1 (docs/PLAN.md):
//
//	POST /api/tasks            {brief, kind} -> starts ForgePipeline workflow
//	                           (workflow id: forge-run-<task-id>, policy reject-duplicate),
//	                           returns {task_id, run_id}
//	GET  /api/tasks            list from registry
//	GET  /api/runs/{run_id}    run status: Temporal DescribeWorkflowExecution
//	                           + registry outcome (Temporal is the truth)
//	GET  /healthz
package main

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"os"

	"github.com/fedorenko-sv/forge/internal/config"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := config.Load()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok", "service": "forge-api"})
	})
	mux.HandleFunc("POST /api/tasks", func(w http.ResponseWriter, _ *http.Request) {
		// WP-1: registry.PutTask + client.StartWorkflow(orchestrator.ForgePipeline).
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": "WP-1 implements task intake — see docs/PLAN.md",
		})
	})
	mux.HandleFunc("GET /api/tasks", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": "WP-1 implements task listing — see docs/PLAN.md",
		})
	})

	log.Info("forge api listening (stub)", "addr", cfg.APIAddr)
	if err := http.ListenAndServe(cfg.APIAddr, mux); err != nil {
		log.Error("api server", "err", err)
		os.Exit(1)
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
