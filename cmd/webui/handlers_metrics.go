package main

// registerMetricsRoutes is the WP-8 seam for the built-in metrics page
// (design: in-app metrics page instead of Grafana). Prometheus itself scrapes
// the worker at cfg.MetricsAddr; this page renders a compact status view
// (e.g. scrapes worker /metrics text and summarizes forge_* series).

import "net/http"

func registerMetricsRoutes(mux *http.ServeMux, a *app) {
	mux.HandleFunc("GET /metrics-status", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "WP-8 implements the metrics page (docs/PLAN.md)", http.StatusNotImplemented)
	})
	a.log.Debug("metrics routes: WP-8 placeholders")
}
