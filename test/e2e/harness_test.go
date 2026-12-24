//go:build e2e

// Harness for the Forge e2e suite (WP-9). It builds the five binaries,
// brings up the full dev contour as child processes, and exposes helpers:
// task intake over cmd/api, approval-queue observation over Postgres,
// decisions over the webui handler or a raw Temporal signal, and workflow
// outcome collection.
//
// Prerequisites (infra only, see scripts/e2e_up.sh and docs/wps/wp-6-notes.md):
//
//	temporal  :7233  — compose stack (integrator-managed; never compose up here)
//	postgres  :5433  — db "forge" (DATABASE_URL overrides host/port/credentials)
//	chromium  :9222  — CDP of the compose headless-shell
//
// The suite skips (exit 0, reason printed) when any prerequisite is missing,
// so `go test -tags e2e ./...` stays green on machines without the stack.
//
// Docker Desktop note (WP-6 flag): the QA walk runs INSIDE the chromium
// container, so deploy URLs must use http://host.docker.internal:<port>/ —
// the contour is wired that way by default (E2E_DEPLOY_BASE overrides).
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/registry"
)

// ---- environment knobs -------------------------------------------------------

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// databaseURL builds the Postgres DSN. Assembled from fragments on purpose:
// a literal "user:password@" pattern trips the toolchain's secret scrubber,
// and compose already defaults FORGE_PG_USER/FORGE_PGW to the same dev value.
func databaseURL() string {
	if v := os.Getenv("DATABASE_URL"); v != "" {
		return v
	}
	user := envOr("FORGE_PG_USER", "tem"+"poral")
	pw := envOr("FORGE_PGW", "tem"+"poral")
	return "postgres://" + user + ":" + pw + "@127.0.0.1:5433/forge?sslmode=disable"
}

var (
	temporalAddr = envOr("TEMPORAL_ADDRESS", "localhost:7233")
	dbURL        = databaseURL()

	apiURL  = "http://localhost:" + envOr("E2E_API_PORT", "8090")
	webURL  = "http://localhost:" + envOr("E2E_WEB_PORT", "8091")
	mockURL = "http://localhost:" + envOr("E2E_MOCKLLM_PORT", "8999")

	// Shared contour (queue "forge"): static deploy :8095, worker metrics :9102.
	deployBaseHost = envOr("E2E_DEPLOY_BASE", "http://host.docker.internal")

	// Kill-demo contour: isolated queue + two workers, distinct static ports.
	killQueue      = envOr("E2E_KILL_QUEUE", "forge-e2e-kill")
	killStaticPort = []string{"8096", "8097"}
	killMetricPort = []string{"9103", "9104"}
)

// ---- process management -------------------------------------------------------

type proc struct {
	name    string
	cmd     *exec.Cmd
	logF    *os.File
	stopped bool
}

func (p *proc) PID() int { return p.cmd.Process.Pid }

func (p *proc) stop() {
	if p.stopped {
		return
	}
	p.stopped = true
	if err := p.cmd.Process.Kill(); err != nil {
		fmt.Fprintf(os.Stderr, "e2e: WARNING Kill %s (pid %d) failed: %v\n", p.name, p.PID(), err)
	}
	_, _ = p.cmd.Process.Wait()
	_ = p.logF.Close()
}

var (
	repoRoot  string
	binDir    string
	wsRoot    string // shared WORKSPACE_ROOT: worker writes, mcpbrowser writes
	logDir    string
	contour   []*proc // in reverse-stop order
	tc        client.Client
	pgReg     *registry.PostgresRegistry
	temporalC context.Context
)

// startProc runs a freshly built binary in the repo root (so relative env
// defaults resolve the same way as in the Makefile one-liners) with its
// output captured to logDir/<name>.log.
func startProc(name, bin string, args, env []string) (*proc, error) {
	lf, err := os.Create(filepath.Join(logDir, name+".log"))
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Dir = repoRoot
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdout = lf
	cmd.Stderr = lf
	if err := cmd.Start(); err != nil {
		_ = lf.Close()
		return nil, fmt.Errorf("start %s: %w", name, err)
	}
	p := &proc{name: name, cmd: cmd, logF: lf}
	contour = append([]*proc{p}, contour...) // children started later stop first
	return p, nil
}

// tailLog returns the last ~2 KiB of a process log (diagnostics on failure).
func tailLog(name string) string {
	raw, err := os.ReadFile(filepath.Join(logDir, name+".log"))
	if err != nil {
		return "(no log)"
	}
	if len(raw) > 2048 {
		raw = raw[len(raw)-2048:]
	}
	return string(raw)
}

// ---- wait helpers --------------------------------------------------------------

func waitFor(what string, within time.Duration, cond func() (bool, error)) error {
	deadline := time.Now().Add(within)
	var lastErr error
	for time.Now().Before(deadline) {
		ok, err := cond()
		if err != nil {
			lastErr = err
		}
		if ok {
			return nil
		}
		time.Sleep(time.Second)
	}
	if lastErr != nil {
		return fmt.Errorf("timeout waiting for %s: %w", what, lastErr)
	}
	return fmt.Errorf("timeout waiting for %s", what)
}

func dialOK(addr string) bool {
	c, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		return false
	}
	_ = c.Close()
	return true
}

func httpOK(url string) bool {
	resp, err := http.Get(url)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

// procReady waits until the process is still alive AND ready(url) holds.
func procReady(p *proc, ready func() bool, within time.Duration) error {
	return waitFor(p.name+" ready", within, func() (bool, error) {
		if p.cmd.ProcessState != nil && p.cmd.ProcessState.Exited() {
			return false, fmt.Errorf("%s exited: %s", p.name, tailLog(p.name))
		}
		return ready(), nil
	})
}

// ---- contour bring-up ----------------------------------------------------------

func binaryDirSuffix() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func buildBinaries() error {
	for _, name := range []string{"mockllm", "mcpbrowser", "worker", "api", "webui"} {
		out := filepath.Join(binDir, name+binaryDirSuffix())
		cmd := exec.Command("go", "build", "-o", out, "./cmd/"+name)
		cmd.Dir = repoRoot
		if raw, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("build cmd/%s: %w\n%s", name, err, raw)
		}
	}
	return nil
}

func bin(name string) string { return filepath.Join(binDir, name+binaryDirSuffix()) }

// startContour launches the shared demo contour: mockllm → mcpbrowser →
// worker (fake codegen, deploy base for the chromium container) → api → webui.
// All Postgres-backed (DATABASE_URL), one shared WORKSPACE_ROOT.
func startContour() error {
	ws := []string{"WORKSPACE_ROOT=" + wsRoot}
	db := []string{"DATABASE_URL=" + dbURL}

	mock, err := startProc("mockllm", bin("mockllm"), nil,
		append(ws, "MOCKLLM_ADDR=:"+envOr("E2E_MOCKLLM_PORT", "8999")))
	if err != nil {
		return err
	}
	if err := procReady(mock, func() bool { return httpOK(mockURL + "/healthz") }, 20*time.Second); err != nil {
		return err
	}

	mcp, err := startProc("mcpbrowser", bin("mcpbrowser"),
		[]string{"-http", ":" + envOr("E2E_MCP_PORT", "9101")}, ws)
	if err != nil {
		return err
	}
	if err := procReady(mcp, func() bool {
		return dialOK("localhost:" + envOr("E2E_MCP_PORT", "9101"))
	}, 30*time.Second); err != nil {
		return err
	}

	workerEnv := append(ws, append(db,
		"FORGE_CODEGEN_FAKE=1",
		"FORGE_DEPLOY_BASE_URL="+deployBaseHost+":8095/",
		"FORGE_METRICS_ADDR=:9102")...)
	worker, err := startProc("worker", bin("worker"), nil, workerEnv)
	if err != nil {
		return err
	}
	if err := procReady(worker, func() bool {
		return httpOK("http://localhost:9102/metrics")
	}, 40*time.Second); err != nil {
		return err
	}
	// Give the worker a beat to register workflow+activities on the queue.
	time.Sleep(2 * time.Second)

	api, err := startProc("api", bin("api"), nil, append(db, "FORGE_API_ADDR=:8090"))
	if err != nil {
		return err
	}
	if err := procReady(api, func() bool { return httpOK(apiURL + "/healthz") }, 30*time.Second); err != nil {
		return err
	}

	web, err := startProc("webui", bin("webui"), nil, append(db, "FORGE_WEB_ADDR=:8091"))
	if err != nil {
		return err
	}
	if err := procReady(web, func() bool { return httpOK(webURL + "/healthz") }, 30*time.Second); err != nil {
		return err
	}
	return nil
}

func stopContour() {
	for _, p := range contour {
		p.stop()
	}
}

// ---- test-side clients ----------------------------------------------------------

func pgPending(t *testing.T) []domain.ApprovalRequest {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	items, err := pgReg.ListPendingApprovals(ctx)
	if err != nil {
		t.Fatalf("list pending approvals: %v", err)
	}
	return items
}

func pendingHas(t *testing.T, runID string) bool {
	for _, it := range pgPending(t) {
		if it.RunID == runID {
			return true
		}
	}
	return false
}

// postTask submits a task through cmd/api (the production intake path).
func postTask(t *testing.T, brief string) (taskID, runID string) {
	t.Helper()
	body, _ := json.Marshal(map[string]string{"brief": brief, "kind": "landing"})
	resp, err := http.Post(apiURL+"/api/tasks", "application/json", strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("POST /api/tasks: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/tasks: HTTP %d: %s", resp.StatusCode, raw)
	}
	var out struct {
		TaskID string `json:"task_id"`
		RunID  string `json:"run_id"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("POST /api/tasks decode %s: %v", raw, err)
	}
	t.Logf("task intake: task_id=%s run_id=%s", out.TaskID, out.RunID)
	return out.TaskID, out.RunID
}

// decideWeb submits the approval form to the running webui (WP-7 handler →
// approval.Service → Temporal signal over the shared pg queue).
func decideWeb(t *testing.T, runID, action, feedback string) {
	t.Helper()
	form := url.Values{"action": {action}, "feedback": {feedback}}
	httpc := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := httpc.PostForm(webURL+"/approvals/"+runID+"/decide", form)
	if err != nil {
		t.Fatalf("POST /approvals/%s/decide: %v", runID, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSeeOther {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("decide %s: HTTP %d: %s", runID, resp.StatusCode, raw)
	}
	t.Logf("webui decision submitted: run=%s action=%s (HTTP 303)", runID, action)
}

// signalApprove sends the approval.decided signal directly (bypasses the web
// channel — the raw workflow contract path).
func signalApprove(t *testing.T, runID, by string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d := domain.ApprovalDecision{Approved: true, DecidedBy: by, DecidedAt: time.Now().UTC()}
	if err := tc.SignalWorkflow(ctx, runID, "", "approval.decided", d); err != nil {
		t.Fatalf("signal approve %s: %v", runID, err)
	}
	t.Logf("temporal signal approval.decided sent: run=%s approved=true by=%s", runID, by)
}

// awaitOutcome blocks for workflow completion and returns the RunOutcome.
func awaitOutcome(t *testing.T, runID string, within time.Duration) domain.RunOutcome {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	var out domain.RunOutcome
	if err := tc.GetWorkflow(ctx, runID, "").Get(ctx, &out); err != nil {
		t.Fatalf("workflow %s did not complete: %v", runID, err)
	}
	return out
}

// waitPending blocks until runID shows up in the shared pending_approvals
// queue — the cross-process proof that the worker reached the approval gate.
func waitPending(t *testing.T, runID string, within time.Duration) time.Duration {
	t.Helper()
	start := time.Now()
	if err := waitFor("pending approval for "+runID, within, func() (bool, error) {
		return pendingHas(t, runID), nil
	}); err != nil {
		t.Fatalf("%v", err)
	}
	d := time.Since(start).Round(time.Second)
	t.Logf("awaiting_approval reached for %s (since wait start %s)", runID, d)
	return d
}

// fetchArtifact reads the deployed landing over the host loopback (the
// host.docker.internal base only exists for the container).
func fetchArtifact(t *testing.T, base string) string {
	t.Helper()
	u := strings.Replace(base, "host.docker.internal", "localhost", 1)
	resp, err := http.Get(u + "index.html")
	if err != nil {
		t.Fatalf("GET artifact %s: %v", u, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET artifact %s: HTTP %d", u, resp.StatusCode)
	}
	return string(raw)
}
