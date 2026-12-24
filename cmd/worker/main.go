// Command worker runs the Temporal worker: workflow + activities registration
// and task polling. This file is FROZEN after scaffolding — stage code changes
// under internal/activities, never here (exception: WP-8 adds an interceptor
// to worker.Options).
package main

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"go.temporal.io/sdk/client"
	tw "go.temporal.io/sdk/worker"

	"github.com/fedorenko-sv/forge/internal/activities"
	"github.com/fedorenko-sv/forge/internal/config"
	"github.com/fedorenko-sv/forge/internal/metrics"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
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

	w := tw.New(c, cfg.TaskQueue, tw.Options{})
	// WP-8 exception: interceptors returned by tracing.Setup (OTel stage spans)
	// must be passed into tw.Options. Noop while OTEL_EXPORTER_OTLP_ENDPOINT
	// is unset; panics with a WP-8 marker when it is set but not yet wired.
	_, _ = tracing.Setup(log)
	w.RegisterWorkflow(orchestrator.ForgePipeline)
	w.RegisterActivity(activities.New(activities.Deps{Cfg: cfg}, log))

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
