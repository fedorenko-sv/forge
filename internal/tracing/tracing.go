// OTel tracing for the worker (design component 6: OTel trace per run,
// stages = spans). Intended stack: official Temporal tracing interceptor
// (go.temporal.io/sdk/contrib/opentelemetry v0.9.0: NewWorkflowTracer /
// NewActivityTracer) over an OTLP gRPC exporter.
//
// BUILD STATUS: the frozen go.mod (docs/PLAN.md "Заморожено") does not carry
// go.opentelemetry.io/otel, its sdk/exporters or the temporal contrib module,
// and `go mod tidy` is off-limits for a WP. Until the architect lands them,
// Setup returns an empty interceptor chain so the worker compiles and runs
// without tracing; the ready-to-apply implementation lives in otlp_on.go
// behind `-tags otlp` (does not compile and cannot be exercised until those
// modules are in go.mod — honest status in docs/wps/wp-8-notes.md).
package tracing

import (
	"log/slog"
	"os"

	"go.temporal.io/sdk/interceptor"
)

// Endpoint env (OTel SDK standard; compose profile "otel" ships a collector):
//
//	OTEL_EXPORTER_OTLP_ENDPOINT  e.g. http://localhost:4317
//	                             empty = tracing off (offline dev stays free)
const EnvEndpoint = "OTEL_EXPORTER_OTLP_ENDPOINT"

// ServiceName env (optional override for the OTLP resource attribute).
const EnvServiceName = "OTEL_SERVICE_NAME"

// DefaultServiceName is reported when EnvServiceName is empty.
const DefaultServiceName = "forge-worker"

// Enabled reports whether OTLP export is configured.
func Enabled() bool { return os.Getenv(EnvEndpoint) != "" }

// ServiceName returns the resource service.name for the worker process.
func ServiceName() string {
	if v := os.Getenv(EnvServiceName); v != "" {
		return v
	}
	return DefaultServiceName
}

// Config is the resolved tracing configuration (validated in Setup).
type Config struct {
	Endpoint    string
	ServiceName string
	// Available is false when the endpoint is set but the OTel dependencies
	// are not part of the build, i.e. interceptors will be empty.
	Available bool
}

// Setup builds the tracer provider and returns the worker interceptor chain.
// Called from cmd/worker/main.go; noop when disabled.
//
// When OTEL_EXPORTER_OTLP_ENDPOINT is unset this is a clean no-op (offline dev
// stays dependency-free). When it is set but the OTel modules are not in
// go.mod yet, it logs a warning and still returns an empty chain — the worker
// must never fail to start over observability.
func Setup(log *slog.Logger) ([]interceptor.WorkerInterceptor, Config) {
	cfg := Config{Endpoint: os.Getenv(EnvEndpoint), ServiceName: ServiceName()}
	if cfg.Endpoint == "" {
		log.Info("otel tracing disabled", "set", EnvEndpoint)
		return nil, cfg
	}
	if exporterAvailable() {
		ics, err := setupOTLP(log, cfg)
		if err != nil {
			log.Warn("otel setup failed, continuing without tracing", "endpoint", cfg.Endpoint, "err", err)
			return nil, cfg
		}
		cfg.Available = true
		return ics, cfg
	}
	log.Warn("otel tracing requested but exporter not linked: go.opentelemetry.io/otel + "+
		"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc + "+
		"go.temporal.io/sdk/contrib/opentelemetry are not in go.mod (frozen). "+
		"Build with -tags otlp once they land; see internal/tracing/otlp_on.go and docs/wps/wp-8-notes.md.",
		"endpoint", cfg.Endpoint, "service_name", cfg.ServiceName)
	return nil, cfg
}
