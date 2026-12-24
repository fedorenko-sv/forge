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
	act, err := sdkinterceptor.NewActivityTracer(sdkinterceptor.WithTracerProvider(tp), sdkinterceptor.WithTracer(tracer))
	if err != nil {
		return nil, err
	}
	wf, err := sdkinterceptor.NewWorkflowTracer(sdkinterceptor.WithTracerProvider(tp), sdkinterceptor.WithTracer(tracer))
	if err != nil {
		return nil, err
	}
	// contrib tracers satisfy interceptor.WorkerInterceptor; if the landed
	// contrib version changed shapes, adapt here (this file is only compiled
	// with `-tags otlp` after the deps merge).
	return []interceptor.WorkerInterceptor{act, wf}, nil
}
