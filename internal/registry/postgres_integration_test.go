package registry

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/fedorenko-sv/forge/internal/domain"
)

// Integration tests run against a real Postgres and are gated on DATABASE_URL
// (docs/PLAN.md WP-1 acceptance). Without the env var they skip, so
// `go test ./...` stays green on a machine without infra:
//
//	DATABASE_URL=postgres://temporal:***@localhost:5433/forge?sslmode=disable \
//	  go test ./internal/registry/ -run Integration

func newIntegrationRegistry(t *testing.T) (*PostgresRegistry, context.Context) {
	t.Helper()
	url := os.Getenv("DATABASE_URL")
	if url == "" {
		t.Skip("DATABASE_URL not set; skipping Postgres integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	r, err := NewPostgres(ctx, url)
	if err != nil {
		t.Fatalf("NewPostgres: %v", err)
	}
	t.Cleanup(r.Close)
	return r, ctx
}

// uniqueSuffix keeps parallel WP runs from colliding on the shared dev DB.
func uniquePrefix(t *testing.T) string {
	return fmt.Sprintf("itest-%d", time.Now().UnixNano())
}

func TestIntegrationPostgresRoundTrip(t *testing.T) {
	r, ctx := newIntegrationRegistry(t)
	p := uniquePrefix(t)
	taskID := p + "-task"
	runID := RunIDForTaskID(taskID)
	started := time.Now().UTC().Truncate(time.Microsecond)

	t.Cleanup(func() {
		background, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		r.pool.Exec(background, `DELETE FROM stage_runs WHERE run_id=$1`, runID)
		r.pool.Exec(background, `DELETE FROM run_outcomes WHERE run_id=$1`, runID)
		r.pool.Exec(background, `DELETE FROM decisions WHERE run_id=$1`, runID)
		r.pool.Exec(background, `DELETE FROM pending_approvals WHERE run_id=$1`, runID)
		r.pool.Exec(background, `DELETE FROM tasks WHERE id=$1`, taskID)
	})

	// PutTask + GetTask (labels round-trip; re-Put is an idempotent upsert).
	task := domain.Task{
		ID: taskID, Brief: "landing for cafe Par", Kind: "landing",
		Labels: map[string]string{"src": "itest"}, CreatedAt: time.Now().UTC(),
	}
	if err := r.PutTask(ctx, task); err != nil {
		t.Fatalf("PutTask: %v", err)
	}
	if err := r.PutTask(ctx, task); err != nil { // upsert must not fail
		t.Fatalf("PutTask(retry): %v", err)
	}
	got, found, err := r.GetTask(ctx, taskID)
	if err != nil || !found {
		t.Fatalf("GetTask: found=%v err=%v", found, err)
	}
	if got.Brief != task.Brief || got.Labels["src"] != "itest" {
		t.Errorf("GetTask mismatch: %+v", got)
	}
	if _, found, _ := r.GetTask(ctx, p+"-missing"); found {
		t.Error("unknown task must not be found")
	}

	// Stage run upsert by PK: writing the same (run,stage,attempt,started)
	// twice — the retry/replay case (R4) — must yield exactly one row.
	stage := domain.StageRun{
		RunID: runID, Stage: domain.StageScore, Attempt: 1,
		Status:    domain.StageSucceeded,
		Cost:      domain.Cost{TokensIn: 10, TokensOut: 2, Estimated: true},
		StartedAt: started, EndedAt: started.Add(time.Second),
	}
	if err := r.PutStageRun(ctx, stage); err != nil {
		t.Fatalf("PutStageRun: %v", err)
	}
	stage.Status = domain.StageSucceeded // replay writes identical row
	if err := r.PutStageRun(ctx, stage); err != nil {
		t.Fatalf("PutStageRun(replay): %v", err)
	}
	var n int
	if err := r.pool.QueryRow(ctx,
		`SELECT count(*) FROM stage_runs WHERE run_id=$1`, runID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("stage run replay produced %d rows, want 1", n)
	}

	// Approval queue: enqueue (idempotent), list, then decision removes it.
	if err := r.EnqueuePending(ctx, domain.ApprovalRequest{
		RunID: runID, TaskID: taskID, BaseURL: "http://x/y/", Summary: "ready",
	}); err != nil {
		t.Fatalf("EnqueuePending: %v", err)
	}
	if err := r.EnqueuePending(ctx, domain.ApprovalRequest{
		RunID: runID, TaskID: taskID, BaseURL: "http://x/y/", Summary: "ready",
	}); err != nil {
		t.Fatalf("EnqueuePending(retry): %v", err)
	}
	pending, err := r.ListPendingApprovals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var seen bool
	for _, a := range pending {
		if a.RunID == runID {
			seen = true
		}
	}
	if !seen {
		t.Errorf("run %s not in ListPendingApprovals (%d rows)", runID, len(pending))
	}

	decision := domain.ApprovalDecision{
		Approved: true, DecidedBy: "itest", DecidedAt: time.Now().UTC(),
	}
	if err := r.PutDecision(ctx, runID, decision); err != nil {
		t.Fatalf("PutDecision: %v", err)
	}
	if err := r.PutDecision(ctx, runID, decision); err != nil { // idempotent
		t.Fatalf("PutDecision(replay): %v", err)
	}
	pending, err = r.ListPendingApprovals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range pending {
		if a.RunID == runID {
			t.Error("decision must clear the pending approval row")
		}
	}

	// Run outcome: upsert + task status mirror + GetRun assembly.
	outcome := domain.RunOutcome{
		RunID:  runID,
		Status: domain.StatusDone,
		Stages: []domain.StageRun{stage},
		Cost:   domain.Cost{Rubles: 1.5, Estimated: true},
	}
	if err := r.PutRunOutcome(ctx, outcome); err != nil {
		t.Fatalf("PutRunOutcome: %v", err)
	}
	if err := r.PutRunOutcome(ctx, outcome); err != nil { // idempotent
		t.Fatalf("PutRunOutcome(replay): %v", err)
	}
	d, found, err := r.GetRun(ctx, runID)
	if err != nil || !found {
		t.Fatalf("GetRun: found=%v err=%v", found, err)
	}
	if d.TaskID != taskID {
		t.Errorf("GetRun task_id = %q, want %q", d.TaskID, taskID)
	}
	if d.Outcome == nil || d.Outcome.Status != domain.StatusDone {
		t.Errorf("GetRun outcome wrong: %+v", d.Outcome)
	}
	if len(d.Stages) != 1 || d.Stages[0].Status != domain.StageSucceeded {
		t.Errorf("GetRun stages wrong: %+v", d.Stages)
	}
	if d.Stages[0].Cost.Rubles != stage.Cost.Rubles {
		t.Errorf("stage cost round-trip: %+v", d.Stages[0].Cost)
	}
	if d.Decision == nil || !d.Decision.Approved {
		t.Errorf("GetRun decision wrong: %+v", d.Decision)
	}
	// tasks.status mirrored from the terminal outcome.
	var status string
	if err := r.pool.QueryRow(ctx,
		`SELECT status FROM tasks WHERE id=$1`, taskID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != string(domain.StatusDone) {
		t.Errorf("tasks.status = %q, want %q", status, domain.StatusDone)
	}

	// ListTasks sees the task with its derived run id.
	rows, err := r.ListTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var inList bool
	for _, row := range rows {
		if row.Task.ID == taskID {
			inList = true
			if row.RunID != runID || row.Status != string(domain.StatusDone) {
				t.Errorf("ListTasks row wrong: %+v", row)
			}
		}
	}
	if !inList {
		t.Error("task missing from ListTasks")
	}

	// DeleteTask: the intake rollback path.
	if err := r.DeleteTask(ctx, taskID); err != nil {
		t.Fatalf("DeleteTask: %v", err)
	}
	if _, found, _ := r.GetTask(ctx, taskID); found {
		t.Error("DeleteTask did not remove the row")
	}
}

func TestIntegrationPostgresMigrationReapply(t *testing.T) {
	r, ctx := newIntegrationRegistry(t)
	// Second connect must re-run Migrate without error (idempotent schema).
	if err := r.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

// TestIntegrationMigration0002CardFields verifies the WP-10 migration on the
// live dev database (which predates the new columns): the columns must exist
// after connect, Migrate must be idempotent, and the card fields must
// round-trip through EnqueuePending/ListPendingApprovals.
func TestIntegrationMigration0002CardFields(t *testing.T) {
	r, ctx := newIntegrationRegistry(t)
	p := uniquePrefix(t)
	runID := RunIDForTaskID(p + "-task")

	t.Cleanup(func() {
		background, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		r.pool.Exec(background, `DELETE FROM pending_approvals WHERE run_id=$1`, runID)
	})

	// Re-apply must be a no-op (schema_migrations gate + IF NOT EXISTS).
	if err := r.Migrate(ctx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}

	rows, err := r.pool.Query(ctx, `
		SELECT column_name FROM information_schema.columns
		WHERE table_name='pending_approvals'
		  AND column_name = ANY($1)`,
		[]string{"brief", "screenshot_path", "qa_passed", "qa_total", "cost_rubles", "attempts"})
	if err != nil {
		t.Fatalf("information_schema: %v", err)
	}
	have := map[string]bool{}
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		have[c] = true
	}
	rows.Close()
	for _, c := range []string{"brief", "screenshot_path", "qa_passed", "qa_total", "cost_rubles", "attempts"} {
		if !have[c] {
			t.Errorf("migration 0002: column %s missing on pending_approvals", c)
		}
	}

	// Card fields round-trip, including through a re-enqueue (retry upsert).
	req := domain.ApprovalRequest{
		RunID: runID, TaskID: p + "-task", BaseURL: "http://crl-ws-25:8095/" + runID + "/",
		Summary: "ok", Brief: "лендинг для кафе", ScreenshotPath: "qa/00_landing_full.png",
		QAPassed: 2, QATotal: 3, CostRubles: 4.25, Attempts: 8,
	}
	if err := r.EnqueuePending(ctx, req); err != nil {
		t.Fatalf("EnqueuePending: %v", err)
	}
	if err := r.EnqueuePending(ctx, req); err != nil {
		t.Fatalf("EnqueuePending (retry): %v", err)
	}
	list, err := r.ListPendingApprovals(ctx)
	if err != nil {
		t.Fatalf("ListPendingApprovals: %v", err)
	}
	var got *domain.ApprovalRequest
	for i := range list {
		if list[i].RunID == runID {
			got = &list[i]
		}
	}
	if got == nil {
		t.Fatal("row not found in ListPendingApprovals")
	}
	if got.Brief != req.Brief || got.ScreenshotPath != req.ScreenshotPath ||
		got.QAPassed != 2 || got.QATotal != 3 || got.CostRubles != 4.25 || got.Attempts != 8 {
		t.Errorf("card fields round-trip: %+v", *got)
	}

	// GetRun exposes the same row with card fields.
	d, found, err := r.GetRun(ctx, runID)
	if err != nil || !found || d.Pending == nil {
		t.Fatalf("GetRun: found=%v err=%v", found, err)
	}
	if d.Pending.ScreenshotPath != req.ScreenshotPath || d.Pending.QATotal != 3 {
		t.Errorf("GetRun pending card fields: %+v", *d.Pending)
	}
}
