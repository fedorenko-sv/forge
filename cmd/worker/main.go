// Command worker runs the Temporal worker: workflow + activities registration
// and task polling. This file is FROZEN after scaffolding — stage code changes
// under internal/activities, never here (exception: WP-8 adds an interceptor
// to worker.Options).
package main

import (
	"context"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"go.temporal.io/sdk/client"
	tw "go.temporal.io/sdk/worker"

	"github.com/fedorenko-sv/forge/internal/activities"
	"github.com/fedorenko-sv/forge/internal/approval"
	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/metrics"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
	"github.com/fedorenko-sv/forge/internal/registry"
	"github.com/fedorenko-sv/forge/internal/tracing"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := config.Load()

	c, err := client.Dial(client.Options{
		HostPort:  cfg.TemporalAddress,
		Namespace: cfg.TemporalNS,
	})
	if err != nil {
		log.Error("cannot dial temporal", "addr", cfg.TemporalAddress, "err", err)
		os.Exit(1)
	}
	defer c.Close()

	// WP-8 exception: interceptor chain into worker.Options — metrics counters
	// + exact-attempt registry rows first, OTel tracers after (empty while
	// OTEL_EXPORTER_OTLP_ENDPOINT is unset).
	metricsIc, closeRegistry := metrics.ForWorker(cfg, log)
	defer closeRegistry()
	traceIc, _ := tracing.Setup(log)
	w := tw.New(c, cfg.TaskQueue, tw.Options{
		Interceptors: append(metricsIc.WorkerInterceptors(), traceIc...),
	})
	// WP-9 integrator exception (pre-approved, docs/wps/wp-7-notes.md §"Проводка
	// для интегратора"): shared registry-backed approval queue so RequestApproval
	// lands in pending_approvals and webui/tgbot see the same queue.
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
	w.RegisterWorkflow(orchestrator.ForgePipeline)
	w.RegisterActivity(activities.New(activities.Deps{Cfg: cfg, Registry: reg,
		Queue: approval.NewRegistryQueue(reg)}, log))

	// Prometheus surface (metrics names: internal/metrics).
	go func() {
		if err := metrics.Serve(cfg.MetricsAddr, log); err != nil {
			log.Error("metrics server", "err", err)
		}
	}()

	if err := w.Start(); err != nil {
		log.Error("worker start", "err", err)
		os.Exit(1)
	}
	log.Info("worker started", "queue", cfg.TaskQueue, "temporal", cfg.TemporalAddress)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	log.Info("shutting down (drain)")
	w.Stop()
}
