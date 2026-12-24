// OTel tracing for the worker (design component 6: OTel trace per run,
// stages = spans). Intended stack: official Temporal tracing interceptor
// (go.temporal.io/sdk/contrib/opentelemetry v0.9.0: NewWorkflowTracer /
// NewActivityTracer) over an OTLP gRPC exporter.
package tracing

import (
	"log/slog"
	"os"
)

// Endpoint env (OTel SDK standard; compose profile "otel" ships a collector):
//
//	OTEL_EXPORTER_OTLP_ENDPOINT  e.g. http://localhost:4317
//	                             empty = tracing off (offline dev stays free)
const EnvEndpoint = "OTEL_EXPORTER_OTLP_ENDPOINT"

// Enabled reports whether OTLP export is configured.
func Enabled() bool { return os.Getenv(EnvEndpoint) != "" }

// Setup builds the tracer provider and returns worker interceptor options.
// Called from cmd/worker/main.go; noop when disabled.
//
// WP-8: sdktrace.TracerProvider + OTLP gRPC exporter + resource
// service.name=forge-worker + contrib/opentelemetry tracers; request the
// contrib module through the architect (go.mod is frozen).
func Setup(log *slog.Logger) (interceptors any, enabled bool) {
	if !Enabled() {
		log.Info("otel tracing disabled", "set", EnvEndpoint)
		return nil, false
	}
	panic("WP-8 implements tracing.Setup (go.temporal.io/sdk/contrib/opentelemetry) — see docs/PLAN.md")
}
