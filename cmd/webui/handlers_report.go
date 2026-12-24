package main

// registerReportRoutes is the WP-8 seam: run report page + workspace file
// serving (docs/PLAN.md WP-8):
//   - GET /runs/{run_id}          report page built via report.Builder
//     (Temporal history; screenshots resolved from FileRef, B1)
//   - GET /files/{run_id}/{path…} serve workspace files by FileRef rel_path,
//     path-jailed under cfg.WorkspaceRoot, content type by extension
//
// The frozen cmd/webui/main.go seeds a.report with report.StubBuilder{}; this
// file replaces it with a builder bound to the app's Temporal client (main.go
// itself stays untouched).
//
// UI tech: server-side html/template, no JS build.

import (
	"bytes"
	"encoding/json"
	"errors"
	"html/template"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/fedorenko-sv/forge/internal/report"
)

// runIDPattern: Temporal workflow ids Forge generates are forge-run-<task-id>;
// keep the charset tight so a run id can never smuggle path separators, and
// reject ".." segments outright.
var runIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,254}$`)

func validRunID(s string) bool {
	return runIDPattern.MatchString(s) && !strings.Contains(s, "..")
}

const reportPage = `<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><title>Run {{.RunID}} — Forge</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<style>
 body{font:15px/1.5 system-ui,sans-serif;margin:0;background:#0f1115;color:#e6e9ef}
 main{max-width:980px;margin:0 auto;padding:24px 16px 64px}
 a{color:#7ab7ff} h1{font-size:22px;margin:0 0 4px;word-break:break-all}
 .muted{color:#9aa3b2}.badge{display:inline-block;padding:2px 10px;border-radius:999px;font-size:13px;font-weight:600}
 .ok{background:#123d1e;color:#7ee2a0}.bad{background:#43151a;color:#ff9aa4}.wait{background:#3a2f10;color:#ffd479}
 table{border-collapse:collapse;width:100%;margin:16px 0}
 th,td{border:1px solid #2a2f3a;padding:6px 10px;text-align:left;vertical-align:top}
 th{background:#171b23;font-weight:600}
 details{margin:6px 0} summary{cursor:pointer;color:#9aa3b2}
 pre{background:#171b23;border:1px solid #2a2f3a;border-radius:6px;padding:10px;overflow:auto;font-size:13px;white-space:pre-wrap}
 .kv{display:flex;flex-wrap:wrap;gap:8px 28px;margin:12px 0}
 .kv div b{display:block;font-size:12px;color:#9aa3b2;font-weight:600}
 .thumbs{display:flex;flex-wrap:wrap;gap:10px}
 .thumbs figure{margin:0}.thumbs img{max-height:140px;border:1px solid #2a2f3a;border-radius:6px;display:block}
 .thumbs figcaption{font-size:12px;color:#9aa3b2;max-width:180px;word-break:break-all}
 .err{color:#ff9aa4}
 nav a{margin-right:16px}
</style></head><body><main>
<nav><a href="/metrics-status">метрики</a></nav>
<h1>{{.RunID}}</h1>
<p>{{if eq .Status "done"}}<span class="badge ok">{{.Status}}</span>
{{else if or (eq .Status "failed") (eq .Status "timed_out")}}<span class="badge bad">{{.Status}}</span>
{{else}}<span class="badge wait">{{.Status}}</span>{{end}}
{{with .ErrorNote}} <span class="err">{{.}}</span>{{end}}</p>
<div class="kv">
 {{with .Brief}}<div><b>бриф</b>{{.}}</div>{{end}}
 {{with .Kind}}<div><b>тип</b>{{.}}</div>{{end}}
 {{with .BaseURL}}<div><b>артефакт</b><a href="{{.}}">{{.}}</a></div>{{end}}
 <div><b>стоимость</b>{{printf "%.2f" .CostRubles}} ₽{{if .Estimated}} (оценка){{end}}</div>
 <div><b>токены</b>{{.TokensIn}} in / {{.TokensOut}} out</div>
 {{if .AutoRegens}}<div><b>авто-регенов</b>{{.AutoRegens}}</div>{{end}}
 {{if .RejectRound}}<div><b>раундов reject</b>{{.RejectRound}}</div>{{end}}
 <div><b>отчёт собран</b>{{.GeneratedAt.Format "2006-01-02 15:04:05"}} UTC</div>
</div>
<h2>Стадии</h2>
<table>
<tr><th>стадия</th><th>статус</th><th>попр.</th><th>старт</th><th>длит.</th><th>итог</th></tr>
{{range .History}}<tr>
 <td>{{.Stage}}</td>
 <td>{{if eq .Status "succeeded"}}✅ {{end}}{{if or (eq .Status "failed") (eq .Status "timed_out")}}❌ {{end}}{{.Status}}</td>
 <td>{{.Attempts}}</td>
 <td>{{if .StartedAt}}{{.StartedAt.Format "15:04:05"}}{{end}}</td>
 <td>{{if .DurationSeconds}}{{printf "%.1f" .DurationSeconds}}s{{end}}</td>
 <td>{{.Summary}}{{with .Error}}<div class="err">{{.}}</div>{{end}}
  {{range .Media}}<div><a href="{{$.MediaURL .}}">{{.}}</a></div>{{end}}
 </td>
</tr>{{end}}
</table>
<h2>Входы/выходы стадий</h2>
{{range .Sections}}<details><summary>{{.Stage}} — {{.Status}}</summary>
{{with .Input}}<p class="muted">input</p><pre>{{.}}</pre>{{end}}
{{with .Output}}<p class="muted">output</p><pre>{{.}}</pre>{{end}}
{{with .Error}}<p class="err">{{.}}</p>{{end}}</details>{{end}}
{{with .Thumbs}}<h2>Скриншоты QA</h2><div class="thumbs">
 {{range .}}<figure><a href="{{.URL}}"><img src="{{.URL}}" alt="{{.Rel}}" loading="lazy"></a><figcaption>{{.Rel}}</figcaption></figure>{{end}}
</div>{{end}}
</main></body></html>`

type viewSection struct {
	Stage, Status, Input, Output, Error string
}

type thumb struct{ Rel, URL string }

type reportView struct {
	*report.Report
	Sections  []viewSection
	Thumbs    []thumb
	MediaFunc func(string) string
}

func (v reportView) MediaURL(rel string) template.URL {
	if v.MediaFunc == nil {
		return ""
	}
	return template.URL(v.MediaFunc(rel))
}

func registerReportRoutes(mux *http.ServeMux, a *app) {
	// Bind the report builder to the shared Temporal client (main.go stays
	// frozen). Tests pre-set a.report and leave a.temporal nil.
	if a.temporal != nil {
		a.report = report.NewTemporalBuilder(a.temporal, a.log)
	}

	tpl := template.Must(template.New("report").Parse(reportPage))

	mux.HandleFunc("GET /runs/{run_id}", func(w http.ResponseWriter, r *http.Request) {
		runID := r.PathValue("run_id")
		if !validRunID(runID) {
			http.Error(w, "bad run id", http.StatusBadRequest)
			return
		}
		rep, err := a.report.Build(r.Context(), runID)
		if err != nil {
			a.log.Error("report build", "run", runID, "err", err)
			http.Error(w, "report unavailable: "+err.Error(), http.StatusNotFound)
			return
		}
		v := reportView{Report: rep}
		v.MediaFunc = func(rel string) string { return rep.Media[rel] }
		for _, s := range rep.History {
			v.Sections = append(v.Sections, viewSection{
				Stage: s.Stage, Status: s.Status,
				Input:  prettyJSON(s.Input),
				Output: prettyJSON(s.Output),
				Error:  s.Error,
			})
		}
		for _, s := range rep.History {
			if s.Stage != "BrowserQA" {
				continue
			}
			for _, rel := range s.Media {
				if strings.HasSuffix(strings.ToLower(rel), ".png") || strings.HasSuffix(strings.ToLower(rel), ".jpg") {
					v.Thumbs = append(v.Thumbs, thumb{Rel: rel, URL: rep.Media[rel]})
				}
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := tpl.Execute(w, v); err != nil {
			a.log.Error("report render", "run", runID, "err", err)
		}
	})

	mux.Handle("GET /files/{run_id}/", http.StripPrefix("/files/", a.fileHandler()))
	a.log.Debug("report routes registered (WP-8)")
}

func prettyJSON(m map[string]any) string {
	if m == nil {
		return ""
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return ""
	}
	return strings.TrimSpace(buf.String())
}

// ---- workspace file serving (path jail under cfg.WorkspaceRoot) --------------

func (a *app) fileHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// r.URL path here is "<run_id>/<rel…>" (after StripPrefix).
		runID, rel, found := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
		if !found || !validRunID(runID) {
			http.Error(w, "bad path", http.StatusBadRequest)
			return
		}
		full, err := resolveWorkspaceFile(a.cfg.WorkspaceRoot, runID, rel)
		if err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		st, err := os.Stat(full)
		if err != nil || st.IsDir() {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		if ct := mimeByExt(full); ct != "" {
			w.Header().Set("Content-Type", ct)
		}
		f, err := os.Open(full)
		if err != nil {
			a.log.Warn("open jailed file", "path", full, "err", err)
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		defer f.Close()
		// ServeContent handles range requests (video/img seeking) and If-Modified-Since.
		http.ServeContent(w, r, filepath.Base(full), st.ModTime(), f)
	})
}

// resolveWorkspaceFile maps (runID, rel) to a path that provably stays under
// root/<runID>/. rel must stay inside the run dir once cleaned (no leading
// ".."), runID must be a single safe segment; anything else is rejected
// outright — clamping silently would make crafted FileRefs point at the
// wrong file.
func resolveWorkspaceFile(root, runID, rel string) (string, error) {
	if runID == "" || strings.ContainsAny(runID, `/\`) || strings.Contains(runID, "..") || strings.ContainsRune(runID, 0) {
		return "", errors.New("bad run id path segment")
	}
	rel = strings.ReplaceAll(rel, "\\", "/")
	if strings.ContainsRune(rel, 0) {
		return "", errors.New("bad rel path")
	}
	cleaned := path.Clean("/" + rel) // absolute-clean kills interior ".." segments
	if cleaned == "/" || cleaned == "/." {
		return "", errors.New("empty rel path")
	}
	// reject what tried to climb above the run dir (relative clean keeps the
	// leading ".." the absolute clean above would silently clamp)
	if up := path.Clean(strings.TrimPrefix(rel, "/")); up == ".." || strings.HasPrefix(up, "../") {
		return "", errors.New("rel path escapes run dir")
	}
	base := filepath.Clean(root)
	full := filepath.Join(base, runID, filepath.FromSlash(strings.TrimPrefix(cleaned, "/")))
	if full != base && !strings.HasPrefix(full, base+string(os.PathSeparator)) {
		return "", errors.New("path escapes workspace root")
	}
	return full, nil
}

// mimeByExt pins content types for the file kinds FileRef produces; unknown
// extensions fall through to ServeContent sniffing. (Windows mime.TypeByExten
// reads the registry and is unreliable for dev extensions.)
func mimeByExt(p string) string {
	switch strings.ToLower(filepath.Ext(p)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".svg":
		return "image/svg+xml"
	case ".html":
		return "text/html; charset=utf-8"
	case ".css":
		return "text/css; charset=utf-8"
	case ".js":
		return "text/javascript; charset=utf-8"
	case ".json":
		return "application/json"
	case ".txt", ".log", ".md":
		return "text/plain; charset=utf-8"
	case ".pdf":
		return "application/pdf"
	case ".webm":
		return "video/webm"
	case ".mp4":
		return "video/mp4"
	}
	return ""
}
