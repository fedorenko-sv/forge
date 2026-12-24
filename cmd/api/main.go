// Command api is the HTTP gateway: task intake + run listing + demo trigger.
//
// WP-1 endpoints (docs/PLAN.md):
//
//	POST /api/tasks            {brief, kind} -> registry.PutTask +
//	                           client.ExecuteWorkflow(orchestrator.ForgePipeline)
//	                           with id forge-run-<task-id>, REJECT_DUPLICATE
//	                           reuse policy, domain.WorkflowInput args;
//	                           returns {task_id, run_id}. Start failure rolls
//	                           the intake row back (DeleteTask).
//	GET  /api/tasks            list from the registry
//	GET  /api/runs/{run_id}    Temporal DescribeWorkflowExecution + registry
//	                           projection (Temporal is the truth; divergence
//	                           is shown, not repaired)
//	GET  /healthz
//
// Storage: Postgres registry when DATABASE_URL is set, in-process Mem
// otherwise (dev/demo mode; the webui/approval queue then share only this
// process).
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/registry"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := config.Load()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var st store = newMemStore()
	if cfg.DatabaseURL != "" {
		pg, err := registry.NewPostgres(ctx, cfg.DatabaseURL)
		if err != nil {
			log.Error("postgres registry unavailable, refusing to start", "err", err)
			os.Exit(1)
		}
		defer pg.Close()
		st = pg
		log.Info("postgres registry connected")
	} else {
		log.Warn("DATABASE_URL not set — using in-memory registry (single-process dev mode)")
	}

	// Lazy dial: api answers /healthz and reads the registry even when
	// Temporal is down; workflow calls fail per-request with a clear error.
	wf, err := client.NewLazyClient(client.Options{
		HostPort:  cfg.TemporalAddress,
		Namespace: cfg.TemporalNS,
	})
	if err != nil {
		log.Error("cannot build temporal client", "addr", cfg.TemporalAddress, "err", err)
		os.Exit(1)
	}
	defer wf.Close()

	s := &server{store: st, wf: wf, taskQueue: cfg.TaskQueue, log: log}
	mux := http.NewServeMux()
	s.routes(mux)

	log.Info("forge api listening", "addr", cfg.APIAddr, "temporal", cfg.TemporalAddress,
		"namespace", cfg.TemporalNS, "queue", cfg.TaskQueue)
	if err := http.ListenAndServe(cfg.APIAddr, mux); err != nil {
		log.Error("api server", "err", err)
		os.Exit(1)
	}
}

// newTaskID returns a compact unique-enough id: 12 hex chars from crypto/rand.
func newTaskID() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
