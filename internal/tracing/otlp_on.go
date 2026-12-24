//go:build otlp

package tracing

import (
	"context"
	"log/slog"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.26.0"
	sdkinterceptor "go.temporal.io/sdk/contrib/opentelemetry"
	"go.temporal.io/sdk/interceptor"
)

// exporterAvailable is true in the `-tags otlp` build, which requires:
//
//	go.opentelemetry.io/otel
//	go.opentelemetry.io/otel/sdk
//	go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc
//	go.temporal.io/sdk/contrib/opentelemetry
//
// (request filed in docs/wps/wp-8-notes.md; go.mod is frozen for WPs).
func exporterAvailable() bool { return true }

// setupOTLP builds the sdktrace TracerProvider (batcher + OTLP gRPC exporter
// to cfg.Endpoint, resource service.name per ServiceName()) and returns the
// official Temporal contrib tracers so every workflow execution becomes one
// trace and every activity attempt a child span (design comp.6).
func setupOTLP(log *slog.Logger, cfg Config) ([]interceptor.WorkerInterceptor, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	exp, err := otlptracegrpc.New(ctx, otlptracegrpc.WithEndpoint(cfg.Endpoint))
	if err != nil {
		return nil, err
	}
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithBatcher(exp),
		sdktrace.WithResource(resource.NewWithAttributes(semconv.SchemaURL,
			semconv.ServiceName(cfg.ServiceName))),
	)
	otel.SetTracerProvider(tp)
	tracer := tp.Tracer("forge-worker")
	log.Info("otel tracing enabled", "endpoint", cfg.Endpoint, "service_name", cfg.ServiceName)
	// contrib v0.9 API: one NewTracingInterceptor serves workflow+activity
	// tracing (it implements WorkerInterceptor + HeaderPropagator).
	ti, err := sdkinterceptor.NewTracingInterceptor(sdkinterceptor.TracerOptions{Tracer: tracer})
	if err != nil {
		return nil, err
	}
	return []interceptor.WorkerInterceptor{ti}, nil
}
