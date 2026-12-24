//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/registry"
)

// TestMain: prereq-gated full-contour e2e. Missing infra → clean skip;
// present infra → build binaries, start mockllm/mcpbrowser/worker/api/webui,
// run the suite against real Temporal/Postgres/chromium, then tear down.
// (No defers around os.Exit — they would not run.)
func TestMain(m *testing.M) {
	if os.Getenv("E2E_SKIP") == "1" {
		fmt.Println("e2e: skipped via E2E_SKIP=1")
		os.Exit(0)
	}

	// Prerequisites: the integrator-managed compose stack only.
	var missing []string
	if !dialOK(temporalAddr) {
		missing = append(missing, "temporal at "+temporalAddr)
	}
	dbu, err := url.Parse(dbURL)
	if err != nil {
		fmt.Printf("e2e: cannot parse DATABASE_URL: %v\n", err)
		os.Exit(1)
	}
	if !dialOK(dbu.Host) {
		missing = append(missing, "postgres at "+dbu.Host)
	}
	if !dialOK(envOr("E2E_CDP_ADDR", "localhost:9222")) {
		missing = append(missing, "chromium CDP at localhost:9222")
	}
	if len(missing) > 0 {
		fmt.Println("e2e: SKIP — missing prerequisites:", missing)
		fmt.Println("e2e: bring up docker compose (postgres temporal chromium) — see scripts/e2e_up.sh")
		os.Exit(0)
	}

	// Repo root: tests run with cwd = test/e2e.
	repoRoot, err = filepath.Abs("../..")
	if err != nil {
		fmt.Println("e2e: repo root:", err)
		os.Exit(1)
	}
	stamp := time.Now().UTC().Format("060102-150405")
	binDir = filepath.Join(os.TempDir(), "forge-e2e-bin-"+stamp)
	wsRoot = filepath.Join(os.TempDir(), "forge-e2e-ws-"+stamp)
	logDir = filepath.Join(binDir, "logs")
	for _, d := range []string{binDir, wsRoot, logDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			fmt.Println("e2e: mkdir", d, err)
			os.Exit(1)
		}
	}
	fmt.Println("e2e: workspace root:", wsRoot)
	fmt.Println("e2e: logs:", logDir)

	if err := buildBinaries(); err != nil {
		fmt.Println("e2e: build failed:", err)
		os.Exit(1)
	}

	tc, err = client.Dial(client.Options{HostPort: temporalAddr, Namespace: "default"})
	if err != nil {
		fmt.Println("e2e: temporal dial:", err)
		os.Exit(1)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	pgReg, err = registry.NewPostgres(ctx, dbURL)
	cancel()
	if err != nil {
		fmt.Println("e2e: postgres registry:", err)
		tc.Close()
		os.Exit(1)
	}

	if err := startContour(); err != nil {
		fmt.Println("e2e: contour bring-up failed:", err)
		stopContour()
		pgReg.Close()
		tc.Close()
		os.Exit(1)
	}
	fmt.Println("e2e: contour up (mockllm :8999, mcpbrowser :9101, worker :9102/:8095, api :8090, webui :8091)")

	code := m.Run()
	stopContour()
	pgReg.Close()
	tc.Close()
	fmt.Println("e2e: contour down; logs kept in", logDir)
	os.Exit(code)
}
