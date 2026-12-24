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
	"context"
	"log/slog"
	"net/http"
	"os"
	"time"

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

	// WP-9 integrator exception (pre-approved, docs/wps/wp-7-notes.md §"Проводка
	// для интегратора"): one PostgresRegistry shared by the approval queue and
	// the read-side registry, so the worker's RequestApproval is decidable here.
	var reg registry.Registry = registry.NewMem()
	if cfg.DatabaseURL != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		pg, err := registry.NewPostgres(ctx, cfg.DatabaseURL)
		if err != nil {
			log.Error("postgres registry unavailable", "err", err)
			os.Exit(1)
		}
		defer pg.Close()
		reg = pg
	}

	a := &app{
		cfg:      cfg,
		log:      log,
		queue:    approval.NewRegistryQueue(reg), // WP-7: queue over the shared registry
		registry: reg,                            // WP-1: PostgresRegistry when DATABASE_URL is set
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
