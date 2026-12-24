package tracing

import (
	"log/slog"
	"testing"
)

func TestDisabledByDefault(t *testing.T) {
	t.Setenv(EnvEndpoint, "")
	if Enabled() {
		t.Fatal("Enabled() true with empty endpoint")
	}
	ics, cfg := Setup(slog.New(slog.DiscardHandler))
	if len(ics) != 0 || cfg.Endpoint != "" || cfg.Available {
		t.Errorf("Setup = %v, %+v; want empty chain when disabled", len(ics), cfg)
	}
}

func TestEndpointSetButExporterUnlinked(t *testing.T) {
	t.Setenv(EnvEndpoint, "http://localhost:4317")
	if !Enabled() {
		t.Fatal("Enabled() false with endpoint set")
	}
	if got := ServiceName(); got != DefaultServiceName {
		t.Errorf("ServiceName = %q, want %q", got, DefaultServiceName)
	}
	// Must degrade to an empty chain, never panic or block.
	ics, cfg := Setup(slog.New(slog.DiscardHandler))
	if len(ics) != 0 {
		t.Errorf("interceptors = %d, want 0 without linked exporter", len(ics))
	}
	if cfg.Endpoint != "http://localhost:4317" || cfg.Available {
		t.Errorf("cfg = %+v", cfg)
	}
}

func TestServiceNameOverride(t *testing.T) {
	t.Setenv(EnvServiceName, "forge-worker-test")
	if got := ServiceName(); got != "forge-worker-test" {
		t.Errorf("ServiceName = %q", got)
	}
}
