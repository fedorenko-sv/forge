package main

// registerReportRoutes is the WP-8 seam (run report + workspace file serving).
//
// WP-8 must provide (docs/PLAN.md WP-8):
//   - GET /runs/{run_id}          report page built via a.report (history+duty)
//   - GET /files/{run_id}/{path…} serve workspace files by FileRef rel_path
//     (path-jailed under cfg.WorkspaceRoot; content types by extension)
import (
	"html/template"
	"net/http"
)

func registerReportRoutes(mux *http.ServeMux, a *app) {
	tpl := template.Must(template.New("r").Parse(
		`<h1>Run report</h1><p>{{.}}</p>`))
	mux.HandleFunc("GET /runs/{run_id}", func(w http.ResponseWriter, _ *http.Request) {
		_ = tpl.Execute(w, "WP-8 implements run reports (docs/PLAN.md)")
	})
	mux.HandleFunc("GET /files/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "WP-8 implements workspace file serving", http.StatusNotImplemented)
	})
	a.log.Debug("report routes: WP-8 placeholders")
}
