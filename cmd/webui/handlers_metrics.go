package main

// registerMetricsRoutes is the WP-8 metrics status page (design: built-in
// metrics page instead of Grafana). Prometheus scrapes the worker at
// cfg.MetricsAddr; this page additionally scrapes the worker's /metrics text
// and renders a compact table of forge_* series, so the demo box shows live
// numbers without any extra service.

import (
	"bufio"
	"context"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

const metricsPage = `<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><title>Forge metrics</title>
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="refresh" content="5">
<style>
 body{font:15px/1.5 system-ui,sans-serif;margin:0;background:#0f1115;color:#e6e9ef}
 main{max-width:980px;margin:0 auto;padding:24px 16px 64px}
 h1{font-size:22px} a{color:#7ab7ff}
 table{border-collapse:collapse;width:100%;margin:12px 0}
 th,td{border:1px solid #2a2f3a;padding:5px 10px;text-align:left;font-size:14px}
 th{background:#171b23} td.num{text-align:right;font-variant-numeric:tabular-nums}
 .err{color:#ff9aa4}.muted{color:#9aa3b2}
 h2{font-size:16px;margin-top:28px}
 .lbl{color:#9aa3b2;font-size:13px}
</style></head><main>
<h1>Метрики воркера</h1>
<p class="muted">{{if .Error}}<span class="err">worker {{.Source}} недоступен: {{.Error}}</span>{{else}}источник: {{.Source}} · обновляется каждые 5 с{{end}}</p>
{{range .Groups}}<h2>{{.Name}}</h2>
<p class="lbl">{{.Help}}</p>
<table><tr><th>labels</th><th>значение</th></tr>
{{range .Rows}}<tr><td>{{.Labels}}</td><td class="num">{{.Value}}</td></tr>{{end}}
</table>{{end}}
{{if not .Groups}}<p class="muted">forge_* серий пока нет — запустите прогон.</p>{{end}}
</main></html>`

type metricRow struct {
	Labels string
	Value  string
}

type metricGroup struct {
	Name string
	Help string
	Rows []metricRow
}

type metricsView struct {
	Source string
	Error  string
	Groups []metricGroup
}

// help texts of the canonical WP-8 surface (internal/metrics constants).
var metricHelp = map[string]string{
	"forge_stage_duration_seconds": "длительность попытки стадии (histogram): stage, status",
	"forge_stage_attempts_total":   "выполненные попытки активностей (с ретраями): stage",
	"forge_llm_tokens_total":       "токены LLM по стадиям: stage, direction, estimated",
	"forge_run_cost_rubles":        "итоговая стоимость прогона ₽ (summary): task_kind",
	"forge_runs_total":             "завершённые прогоны по статусу: status",
}

func registerMetricsRoutes(mux *http.ServeMux, a *app) {
	tpl := template.Must(template.New("metrics").Parse(metricsPage))
	mux.HandleFunc("GET /metrics-status", func(w http.ResponseWriter, r *http.Request) {
		source := workerMetricsURL(a.cfg.MetricsAddr)
		v := metricsView{Source: source}
		body, err := fetchWorkerMetrics(r, source)
		if err != nil {
			v.Error = err.Error()
		} else {
			v.Groups = parseForgeMetrics(body)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := tpl.Execute(w, v); err != nil {
			a.log.Error("metrics page render", "err", err)
		}
	})
	// Also expose the raw worker payload for curl/script consumers.
	mux.HandleFunc("GET /metrics-raw", func(w http.ResponseWriter, r *http.Request) {
		source := workerMetricsURL(a.cfg.MetricsAddr)
		body, err := fetchWorkerMetrics(r, source)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write(body)
	})
	a.log.Debug("metrics routes registered (WP-8)")
}

// workerMetricsURL maps config addr (":9102") to a scrapeable URL.
func workerMetricsURL(addr string) string {
	if strings.HasPrefix(addr, ":") {
		addr = "localhost" + addr
	}
	if !strings.Contains(addr, "://") {
		addr = "http://" + addr
	}
	return strings.TrimRight(addr, "/") + "/metrics"
}

func fetchWorkerMetrics(r *http.Request, url string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("worker returned %s", resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

// parseForgeMetrics parses the Prometheus text exposition format, keeping
// only forge_* series; samples of the same family are grouped, sorted.
// Histogram *_bucket/*_created lines are dropped; base series plus *_sum /
// *_count are kept as readable rows.
func parseForgeMetrics(body []byte) []metricGroup {
	byName := map[string]*metricGroup{}
	var names []string
	help := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(string(body)))
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "# HELP ") {
			rest := strings.TrimPrefix(line, "# HELP ")
			if n, h, ok := strings.Cut(rest, " "); ok {
				help[n] = h
			}
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		// exposition: name[{labels}] value [timestamp]
		var name, labels, rest string
		if i := strings.IndexByte(line, '{'); i >= 0 {
			name = line[:i]
			end := strings.IndexByte(line, '}')
			if end < 0 {
				continue
			}
			labels = line[i+1 : end]
			rest = strings.TrimSpace(line[end+1:])
		} else {
			var ok bool
			name, rest, ok = strings.Cut(line, " ")
			if !ok {
				continue
			}
			rest = strings.TrimSpace(rest)
		}
		if !strings.HasPrefix(name, "forge_") {
			continue
		}
		if strings.HasSuffix(name, "_bucket") || strings.HasSuffix(name, "_created") {
			continue
		}
		val, _, _ := strings.Cut(rest, " ")
		if f, err := strconv.ParseFloat(val, 64); err == nil {
			val = strconv.FormatFloat(f, 'f', -1, 64)
		} else {
			continue
		}
		g := byName[name]
		if g == nil {
			g = &metricGroup{Name: name}
			byName[name] = g
			names = append(names, name)
		}
		g.Rows = append(g.Rows, metricRow{Labels: cleanLabels(labels), Value: val})
	}
	for _, n := range names {
		g := byName[n]
		g.Help = metricHelp[n]
		if g.Help == "" {
			g.Help = help[n]
		}
		sort.Slice(g.Rows, func(i, j int) bool { return g.Rows[i].Labels < g.Rows[j].Labels })
	}
	sort.Strings(names)
	out := make([]metricGroup, 0, len(names))
	for _, n := range names {
		out = append(out, *byName[n])
	}
	return out
}

func cleanLabels(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "—"
	}
	return s
}
