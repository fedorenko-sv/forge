//go:build !otlp

package tracing

import (
	"errors"
	"log/slog"

	"go.temporal.io/sdk/interceptor"
)

// exporterAvailable reports whether the OTLP exporter + temporal contrib
// tracing modules are linked into this build. They are not part of the
// frozen go.mod yet (docs/PLAN.md "Заморожено"); the `otlp` build-tag variant
// (otlp_on.go) flips to true once the architect lands them.
func exporterAvailable() bool { return false }

// setupOTLP is compiled out without `-tags otlp`: the OTel modules are not in
// the frozen go.mod yet. See otlp_on.go for the real wiring.
func setupOTLP(*slog.Logger, Config) ([]interceptor.WorkerInterceptor, error) {
	return nil, errors.New("otel exporter not linked: build with -tags otlp once go.mod carries the otel modules")
}
