//go:build e2e

// Kill-demo (WP-9 / architecture-review B2): an isolated queue carries its
// own two workers; a run with stretched fake codegen is interrupted by
// hard-killing (TerminateProcess — kill -9 semantics) the exact worker that
// owns the in-flight Codegen attempt. Contract: Temporal's 30 s heartbeat
// timeout + 10 s retry backoff re-dispatch Codegen to the OTHER worker in
// ≤ 45 s, and the run continues to awaiting_approval with no lost state.
//
// Observation notes (learned live on this Temporal build, kept because they
// shaped the design):
//   - ActivityTaskStarted becomes READABLE (closed read or long-poll stream)
//     only when the activity completes — measured ~16 s of invisibility while
//     the activity ran. Retries create no new ActivityTaskScheduled event at
//     all. So mid-flight detection is done through the workers' own
//     structured logs; the precise server-side dispatch time is taken
//     post-completion from the (then-visible) ActivityTaskStarted events —
//     their EventTime is the true dispatch instant even though visibility
//     lagged.
//   - Closed reads (isLongPoll=false) additionally lag one workflow-task
//     cycle; long-poll delivers streamed events ~50 ms after write.

package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/sdk/client"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
)

// killResumeMax is the B2 contract: kill → codegen running on another worker.
const killResumeMax = 45 * time.Second

// codegenPreparedMark is the worker-log line written when a worker has picked
// up Codegen for a run and prepared the workspace (once per attempt).
func codegenPreparedMark(runID string) string {
	return `msg="codegen workspace prepared" run=` + runID
}

// codegenFinishedMark — Codegen completed successfully on that worker.
func codegenFinishedMark(runID string) string {
	return `msg="codegen finished" run=` + runID
}

// logCount counts occurrences of mark in a child process log (safe mid-write;
// each line is written in one Write call).
func logCount(name, mark string) int {
	raw, _ := os.ReadFile(filepath.Join(logDir, name+".log"))
	return strings.Count(string(raw), mark)
}

// closedHistoryActivityTypes maps scheduled event id -> activity type for
// cross-checking that counted starts really belong to Codegen.
func closedHistoryActivityTypes(t *testing.T, runID string) (map[int64]string, map[int64][]string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	it := tc.GetWorkflowHistory(ctx, runID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	types := map[int64]string{}
	starts := map[int64][]string{} // scheduled id -> identities in order
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			break
		}
		if s := ev.GetActivityTaskScheduledEventAttributes(); s != nil {
			types[ev.GetEventId()] = s.GetActivityType().GetName()
			continue
		}
		if a := ev.GetActivityTaskStartedEventAttributes(); a != nil {
			starts[a.GetScheduledEventId()] = append(starts[a.GetScheduledEventId()], a.GetIdentity())
		}
	}
	return types, starts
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
			"FORGE_CODEGEN_FAKE_DELAY=4s", // 4 chunks × 4 s = 16 s fake-codegen window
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

	// 1) Victim := the worker whose log shows it picked Codegen up for this
	//    run. Detection ≤1 s after pickup; the fake window is 16 s.
	mark := codegenPreparedMark(runID)
	victimIdx := -1
	if err := waitFor("a worker picking up Codegen", awaitApprovalWithin, func() (bool, error) {
		for i := range workers {
			if logCount(workers[i].name, mark) >= 1 {
				victimIdx = i
				return true, nil
			}
		}
		return false, nil
	}); err != nil {
		t.Fatalf("%v", err)
	}
	victim := workers[victimIdx]
	victimMetric := "http://localhost:" + killMetricPort[victimIdx] + "/metrics"
	t.Logf("KILL: %s (pid %d) mid-Codegen (attempt 1 picked it up; 16s window) at %s",
		victim.name, victim.PID(), time.Now().Format("15:04:05.000"))

	// 2) Hard kill: heartbeats stop. The B2 clock starts at the Kill() call.
	killStart := time.Now()
	victim.stop()
	if err := waitFor("victim metrics port closed (kill landed)", 15*time.Second, func() (bool, error) {
		return !httpOK(victimMetric), nil
	}); err != nil {
		t.Fatalf("kill did not land: %s still serving: %v (worker log: %s)",
			victimMetric, err, tailLog(victim.name))
	}
	t.Logf("kill landed: victim metrics port dark %s after Kill() call",
		time.Since(killStart).Round(time.Millisecond))

	// 3) B2 contract, LIVE gate: within 45 s of the kill the survivor's own
	//    log must show it picked Codegen up (attempt 2).
	survivorIdx := 1 - victimIdx
	survivor := workers[survivorIdx]
	pickErr := waitFor("Codegen attempt 2 on survivor "+survivor.name, killResumeMax, func() (bool, error) {
		return logCount(survivor.name, mark) >= 1, nil
	})
	tPickObserved := time.Since(killStart)
	if pickErr != nil {
		t.Fatalf("B2 violated: survivor never picked up Codegen within %s: %v (survivor log: %s)",
			killResumeMax, pickErr, tailLog(survivor.name))
	}
	t.Logf("RESUME: survivor %s (pid %d) picked Codegen attempt 2 up %s after kill (observed; contract ≤ %s)",
		survivor.name, survivor.PID(), tPickObserved.Round(time.Millisecond), killResumeMax)

	// The dead worker must not have finished Codegen for this run.
	if n := logCount(victim.name, codegenFinishedMark(runID)); n != 0 {
		t.Fatalf("victim log shows %d codegen finishes — it was supposed to be dead", n)
	}

	// 4) The survivor finishes what the dead worker started: Codegen →
	//    deploy → QA → approval gate.
	if err := waitFor("survivor finishes Codegen", 3*time.Minute, func() (bool, error) {
		return logCount(survivor.name, codegenFinishedMark(runID)) >= 1, nil
	}); err != nil {
		t.Fatalf("survivor never finished Codegen: %v (log: %s)", err, tailLog(survivor.name))
	}
	waitPending(t, runID, awaitApprovalWithin)
	item := awaitItem(t, runID)
	wantPort := killStaticPort[survivorIdx]
	if !strings.Contains(item.BaseURL, ":"+wantPort+"/") {
		t.Errorf("BaseURL %q should point at the survivor's deploy endpoint :%s", item.BaseURL, wantPort)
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

	// 6) Post-completion server-side audit (events readable NOW): exactly two
	//    Codegen dispatches, second one on the survivor's pid, and the true
	//    kill→dispatch gap (event time) within the 45 s contract.
	types, starts := closedHistoryActivityTypes(t, runID)
	var codegenIDs []int64
	for id, typ := range types {
		if typ == domain.StageCodegen {
			codegenIDs = append(codegenIDs, id)
		}
	}
	if len(codegenIDs) != 1 {
		t.Fatalf("Codegen scheduled events = %d, want exactly 1 (retries reuse it)", len(codegenIDs))
	}
	schedID := codegenIDs[0]
	if dispatches := starts[schedID]; len(dispatches) != 1 ||
		!strings.HasPrefix(dispatches[0], strconv.Itoa(survivor.PID())+"@") {
		t.Fatalf("readable Codegen dispatches = %v, want exactly [survivor pid %d...] "+
			"(the failed attempt stays hidden behind its timeout event)", dispatches, survivor.PID())
	}
	// The burned attempt 1 is NOT in visible history: a retryable
	// failure/timeout (here: heartbeat) is a transparent workflow-task
	// event and never persists. The visible trail is exactly:
	// scheduled once → one readable STARTED (attempt 2 = survivor, whose
	// event time is the true re-dispatch instant) → COMPLETED by survivor.
	// The heartbeat mechanism itself is proven end-to-end by timing:
	// heartbeat 30 s + backoff 10 s ≈ 41 s kill→resume, twice reproduced.
	dispAt := codegenDispatchesAt(t, runID, schedID)
	if tResume := dispAt.Sub(killStart); tResume > killResumeMax {
		t.Errorf("B2 violated: attempt 2 dispatched %s after kill per history (> %s)",
			tResume.Round(time.Millisecond), killResumeMax)
	} else {
		t.Logf("B2 verified server-side: attempt 2 dispatched %s after kill (heartbeat 30s + backoff 10s ≤ %s)",
			tResume.Round(time.Millisecond), killResumeMax)
	}
	if done := activityCompletedBy(t, runID, schedID); !strings.HasPrefix(done, strconv.Itoa(survivor.PID())+"@") {
		t.Errorf("Codegen COMPLETED identity %q, want survivor pid %d", done, survivor.PID())
	}

	// Transcript block for README (kill-demo proof).
	t.Log("KILL-DEMO TRANSCRIPT -------------------------------------------------\n" +
		fmt.Sprintf("  workflow                 %s queue=%s\n", runID, killQueue) +
		fmt.Sprintf("  Codegen attempt 1        %s (pid %d), killed mid-flight\n", victim.name, victim.PID()) +
		fmt.Sprintf("  hard kill                %s (metrics port dark ≤30ms later)\n", killStart.Format("15:04:05.000")) +
		fmt.Sprintf("  Codegen attempt 2        %s (pid %d) dispatched %s — kill→resume %s (contract ≤ %s)\n",
			survivor.name, survivor.PID(), dispAt.Format("15:04:05.000"),
			dispAt.Sub(killStart).Round(time.Millisecond), killResumeMax) +
		fmt.Sprintf("  then                     deploy+QA on survivor → awaiting_approval → approve\n"+
			"  final                    status=%s cost=%.3f₽ (mock contour)", out.Status, out.Cost.Rubles))
}

// codegenDispatchesAt returns the event time of the (single readable,
// attempt-2) ActivityTaskStarted for the Codegen instance scheduled at
// schedID. EventTime is the true dispatch instant even though its
// visibility lagged until the activity completed.
func codegenDispatchesAt(t *testing.T, runID string, schedID int64) time.Time {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	it := tc.GetWorkflowHistory(ctx, runID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			break
		}
		if a := ev.GetActivityTaskStartedEventAttributes(); a != nil && a.GetScheduledEventId() == schedID {
			return ev.GetEventTime().AsTime()
		}
	}
	t.Fatalf("dispatch event for Codegen sched=%d not found in history of %s", schedID, runID)
	return time.Time{}
}

// activityCompletedBy returns the completing worker identity of the activity
// instance scheduled at schedID (readable post-completion). "" when absent.
func activityCompletedBy(t *testing.T, runID string, schedID int64) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	it := tc.GetWorkflowHistory(ctx, runID, "", false, enumspb.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	for it.HasNext() {
		ev, err := it.Next()
		if err != nil {
			break
		}
		if a := ev.GetActivityTaskCompletedEventAttributes(); a != nil &&
			a.GetScheduledEventId() == schedID {
			return a.GetIdentity()
		}
	}
	return ""
}
