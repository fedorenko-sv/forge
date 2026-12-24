//go:build e2e

// Kill-demo (WP-9 / architecture-review B2): an isolated queue carries its
// own two workers; a run with stretched fake codegen is interrupted by
// hard-killing (TerminateProcess — kill -9 semantics) the exact worker that
// owns the in-flight Codegen attempt (identified via the identity recorded on
// the ActivityTaskStarted history event). Contract: Temporal's 30 s heartbeat
// timeout + 10 s retry backoff put the retry on the OTHER worker in ≤ 45 s,
// and the run continues to awaiting_approval with no lost state.

package e2e

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
)

// killResumeMax is the B2 contract: kill → retry started on another worker.
const killResumeMax = 45 * time.Second

// codegenStart is one Codegen ActivityTaskStarted observation.
type codegenStart struct {
	identity string
	when     time.Time
	pid      int
}

// pollCodegenStarts scans the full history and returns every Codegen attempt
// start (identity = "<pid>@<host>" from the worker that picked it up).
func pollCodegenStarts(t *testing.T, runID string) []codegenStart {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	it := tc.GetWorkflowHistory(ctx, runID, "", false,
		enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	byID := map[int64]string{} // scheduled event id -> activity type
	var out []codegenStart
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			t.Fatalf("read history of %s: %v", runID, err)
		}
		if a := ev.GetActivityTaskScheduledEventAttributes(); a != nil {
			byID[ev.GetEventId()] = a.GetActivityType().GetName()
			continue
		}
		a := ev.GetActivityTaskStartedEventAttributes()
		if a == nil || byID[a.GetScheduledEventId()] != domain.StageCodegen {
			continue
		}
		ident := a.GetIdentity()
		pid, _ := strconv.Atoi(strings.SplitN(ident, "@", 2)[0])
		out = append(out, codegenStart{identity: ident, when: ev.GetEventTime().AsTime(), pid: pid})
	}
	return out
}

func TestE2EKillWorkerMidCodegen(t *testing.T) {
	// Isolated contour: two workers on their own queue and static ports so
	// the kill cannot touch the shared-flow tests.
	var workers []*proc
	defer func() {
		for _, w := range workers {
			w.stop()
		}
	}()
	for i := range 2 {
		env := append(
			[]string{"WORKSPACE_ROOT=" + wsRoot, "DATABASE_URL=" + dbURL},
			"FORGE_TASK_QUEUE="+killQueue,
			"FORGE_CODEGEN_FAKE=1",
			"FORGE_CODEGEN_FAKE_DELAY=4s",
			fmt.Sprintf("FORGE_DEPLOY_STATIC_ADDR=:%s", killStaticPort[i]),
			fmt.Sprintf("FORGE_DEPLOY_BASE_URL=%s:%s/", deployBaseHost, killStaticPort[i]),
			fmt.Sprintf("FORGE_METRICS_ADDR=:%s", killMetricPort[i]),
		)
		name := fmt.Sprintf("kill-worker-%d", i+1)
		w, err := startProc(name, bin("worker"), nil, env)
		if err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
		workers = append(workers, w)
		if err := procReady(w, func() bool {
			return httpOK("http://localhost:" + killMetricPort[i] + "/metrics")
		}, 40*time.Second); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	time.Sleep(2 * time.Second)

	runID := fmt.Sprintf("%s-e2ekill-%d", orchestrator.WorkflowIDPrefix, time.Now().Unix())
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	_, err := tc.ExecuteWorkflow(ctx, client.StartWorkflowOptions{
		ID:        runID,
		TaskQueue: killQueue,
	}, orchestrator.ForgePipeline, domain.WorkflowInput{
		Task: domain.Task{ID: strings.TrimPrefix(runID, orchestrator.WorkflowIDPrefix+"-"),
			Brief: "лендинг для кофейни «Пар» (kill-demo e2e)", Kind: "landing",
			CreatedAt: time.Now().UTC()},
	})
	cancel()
	if err != nil {
		t.Fatalf("start kill workflow: %v", err)
	}
	t.Logf("kill-demo workflow started: %s queue=%s", runID, killQueue)

	// 1) Wait until a Codegen attempt is in flight on one of the workers.
	var first codegenStart
	if err := waitFor("Codegen attempt 1 started", awaitApprovalWithin, func() (bool, error) {
		starts := pollCodegenStarts(t, runID)
		if len(starts) >= 1 {
			first = starts[0]
			return true, nil
		}
		return false, nil
	}); err != nil {
		t.Fatalf("%v", err)
	}
	victimIdx := -1
	for i, w := range workers {
		if w.PID() == first.pid {
			victimIdx = i
		}
	}
	if victimIdx < 0 {
		t.Fatalf("Codegen identity %q matches neither worker pid (%d, %d)",
			first.identity, workers[0].PID(), workers[1].PID())
	}

	// 2) Hard kill at the exact wrong moment: mid-codegen, heartbeats stop.
	killed := workers[victimIdx]
	t.Logf("KILL: %s (pid %d) mid-Codegen attempt 1 (identity %s, started %s)",
		killed.name, killed.PID(), first.identity, first.when.Format(time.RFC3339))
	killed.stop()
	tKill := time.Now()

	// 3) B2 contract: retry appears on the OTHER worker within 45 s.
	var second codegenStart
	resumeErr := waitFor("Codegen attempt 2 on the survivor", killResumeMax, func() (bool, error) {
		starts := pollCodegenStarts(t, runID)
		if len(starts) >= 2 && starts[1].pid != first.pid {
			second = starts[1]
			return true, nil
		}
		return false, nil
	})
	tResume := time.Since(tKill).Round(time.Millisecond)
	if resumeErr != nil {
		t.Fatalf("B2 violated: no Codegen retry on another worker within %s: %v", killResumeMax, resumeErr)
	}
	if second.pid == killed.PID() {
		t.Fatalf("retry ran on the killed worker (impossible?) — identity %q", second.identity)
	}
	survivorIdx := 1 - victimIdx
	t.Logf("RESUME: attempt 2 picked up by %s (pid %d) %s after kill (contract ≤ %s)",
		workers[survivorIdx].name, second.pid, tResume, killResumeMax)

	// 4) The run finishes what the dead worker started: deploy + QA happen on
	//    the survivor and the run reaches the approval gate.
	waitPending(t, runID, awaitApprovalWithin)
	item := awaitItem(t, runID)
	wantPort := killStaticPort[survivorIdx]
	if !strings.Contains(item.BaseURL, ":"+wantPort+"/") {
		t.Errorf("BaseURL %q should point at the survivor's static port :%s", item.BaseURL, wantPort)
	}
	if html := fetchArtifact(t, item.BaseURL); !strings.Contains(html, "<html") {
		t.Error("resumed run did not deploy a readable artifact")
	}

	// 5) Approve via signal → done.
	signalApprove(t, runID, "e2e-kill-demo")
	out := awaitOutcome(t, runID, outcomeWithin)
	if out.Status != domain.StatusDone {
		t.Errorf("status = %s, want done", out.Status)
	}

	// Transcript block for README (kill-demo proof).
	t.Log("KILL-DEMO TRANSCRIPT -------------------------------------------------\n" +
		fmt.Sprintf("  workflow              %s\n", runID) +
		fmt.Sprintf("  Codegen attempt 1     %s on %s (pid %d)\n", first.when.Format("15:04:05"), killed.name, killed.PID()) +
		fmt.Sprintf("  kill -9 (hard kill)   %s\n", tKill.Format("15:04:05.000")) +
		fmt.Sprintf("  Codegen attempt 2     %s on %s (pid %d)\n", second.when.Format("15:04:05"), workers[survivorIdx].name, second.pid) +
		fmt.Sprintf("  kill → resume         %s  (heartbeat 30s + backoff 10s; contract ≤ %s)\n", tResume, killResumeMax) +
		fmt.Sprintf("  final                 status=%s wall-after-resume→done, cost=%.3f₽", out.Status, out.Cost.Rubles))
}
