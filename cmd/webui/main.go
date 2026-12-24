// Command webui is the human surface: approval queue pages, run report,
// metrics status. This file is FROZEN — feature handlers live in sibling files
// owned by single WPs to keep file-level non-overlap (docs/PLAN.md):
//
//	handlers_approval.go — WP-7 (queue list, approve/reject -> temporal signal)
//	handlers_report.go   — WP-8 (run report page, file serving from workspace)
//	handlers_metrics.go  — WP-8 (metrics status page)
//
// UI tech: server-rendered html/template, no JS build (design: minimal web UI).
package main

import (
	"log/slog"
	"net/http"
	"os"

	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/approval"
	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/registry"
	"github.com/fedorenko-sv/forge/internal/report"
)

// app is the dependency bag shared by all handler files.
type app struct {
	cfg      *config.Config
	log      *slog.Logger
	temporal client.Client
	queue    approval.Queue
	registry registry.Registry
	report   report.Builder
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := config.Load()

	a := &app{
		cfg:      cfg,
		log:      log,
		queue:    approval.NewRegistryQueue(registry.NewMem()), // WP-7: queue over registry (integrator: pass the same PostgresRegistry — wp-7-notes)
		registry: registry.NewMem(),                            // WP-1 -> PostgresRegistry
		report:   report.StubBuilder{},
	}
	c, err := client.Dial(client.Options{HostPort: cfg.TemporalAddress, Namespace: cfg.TemporalNS})
	if err != nil {
		log.Error("cannot dial temporal", "addr", cfg.TemporalAddress, "err", err)
		os.Exit(1)
	}
	defer c.Close()
	a.temporal = c

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("ok"))
	})
	registerApprovalRoutes(mux, a)
	registerReportRoutes(mux, a)
	registerMetricsRoutes(mux, a)

	log.Info("forge webui listening", "addr", cfg.WebAddr)
	if err := http.ListenAndServe(cfg.WebAddr, mux); err != nil {
		log.Error("web server", "err", err)
		os.Exit(1)
	}
}
