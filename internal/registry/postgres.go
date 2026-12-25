package registry

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/fedorenko-sv/forge/internal/domain"
	"github.com/fedorenko-sv/forge/internal/orchestrator"
)

// ---- embedded SQL migrations -------------------------------------------------

//go:embed migrations/*.sql
var migrationFS embed.FS

// Migration is one forward-only SQL migration applied inside its own
// transaction and recorded in schema_migrations (applied once, in order).
type Migration struct {
	Version int
	Name    string
	SQL     string
}

// LoadMigrations reads and sorts the embedded migrations/NNNN_*.sql files.
func LoadMigrations() ([]Migration, error) {
	entries, err := fs.Glob(migrationFS, "migrations/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(entries)
	var out []Migration
	for _, e := range entries {
		base := strings.TrimSuffix(strings.TrimPrefix(e, "migrations/"), ".sql")
		var ver int
		if _, err := fmt.Sscanf(base, "%04d_", &ver); err != nil || ver <= 0 {
			return nil, fmt.Errorf("migration %s: name must start with NNNN_", e)
		}
		raw, err := migrationFS.ReadFile(e)
		if err != nil {
			return nil, err
		}
		if len(strings.TrimSpace(string(raw))) == 0 {
			return nil, fmt.Errorf("migration %s: empty", e)
		}
		out = append(out, Migration{Version: ver, Name: base, SQL: string(raw)})
	}
	return out, nil
}

// ---- PostgresRegistry --------------------------------------------------------

// PostgresRegistry is the durable Postgres projection of pipeline state
// (Registry contract + read/query helpers used by the API and web UI).
//
// Write-path idempotency (architecture-review R4): every statement is an
// upsert keyed on the schema primary key, so an activity that re-executes on
// retry/replay rewrites the same row instead of duplicating it.
type PostgresRegistry struct {
	pool *pgxpool.Pool
}

// Compile-time proof the frozen interface is satisfied.
var _ Registry = (*PostgresRegistry)(nil)

// NewPostgres connects to databaseURL (postgres://...), pings, and applies
// pending embedded migrations. Close the pool via Close.
func NewPostgres(ctx context.Context, databaseURL string) (*PostgresRegistry, error) {
	if databaseURL == "" {
		return nil, errors.New("registry: empty database URL")
	}
	pool, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		return nil, fmt.Errorf("registry: parse/connect pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("registry: ping database: %w", err)
	}
	r := &PostgresRegistry{pool: pool}
	if err := r.Migrate(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return r, nil
}

// Pool exposes the underlying pool (used by WP-7's queue on the same DB).
func (r *PostgresRegistry) Pool() *pgxpool.Pool { return r.pool }

// Close releases the connection pool.
func (r *PostgresRegistry) Close() { r.pool.Close() }

// Migrate applies embedded migrations not yet recorded in schema_migrations.
func (r *PostgresRegistry) Migrate(ctx context.Context) error {
	if _, err := r.pool.Exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		version    integer PRIMARY KEY,
		name       text NOT NULL,
		applied_at timestamptz NOT NULL DEFAULT now()
	)`); err != nil {
		return fmt.Errorf("registry: create schema_migrations: %w", err)
	}
	migrations, err := LoadMigrations()
	if err != nil {
		return err
	}
	for _, m := range migrations {
		var exists bool
		if err := r.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE version=$1)`, m.Version,
		).Scan(&exists); err != nil {
			return fmt.Errorf("registry: check migration %d: %w", m.Version, err)
		}
		if exists {
			continue
		}
		err := func() error {
			tx, err := r.pool.Begin(ctx)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, m.SQL); err != nil {
				return fmt.Errorf("migration %s: %w", m.Name, err)
			}
			if _, err := tx.Exec(ctx,
				`INSERT INTO schema_migrations (version, name) VALUES ($1, $2)`,
				m.Version, m.Name); err != nil {
				return err
			}
			return tx.Commit(ctx)
		}()
		if err != nil {
			return fmt.Errorf("registry: migrate: %w", err)
		}
	}
	return nil
}

// ---- Registry contract -------------------------------------------------------

// PutTask implements Registry. Upsert by PK id; keeps the original created_at.
func (r *PostgresRegistry) PutTask(ctx context.Context, t domain.Task) error {
	if err := t.Validate(); err != nil {
		return err
	}
	labels, err := json.Marshal(t.Labels)
	if err != nil {
		return err
	}
	if t.Labels == nil {
		labels = []byte(`{}`)
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO tasks (id, brief, kind, labels, status, created_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (id) DO UPDATE SET
			brief  = EXCLUDED.brief,
			kind   = EXCLUDED.kind,
			labels = EXCLUDED.labels,
			status = EXCLUDED.status`,
		t.ID, t.Brief, t.Kind, labels, string(domain.StatusReceived), orNow(t.CreatedAt))
	return err
}

// GetTask implements Registry.
func (r *PostgresRegistry) GetTask(ctx context.Context, id string) (domain.Task, bool, error) {
	var (
		t       domain.Task
		labels  []byte
		created time.Time
	)
	err := r.pool.QueryRow(ctx,
		`SELECT id, brief, kind, labels, created_at FROM tasks WHERE id=$1`, id).
		Scan(&t.ID, &t.Brief, &t.Kind, &labels, &created)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.Task{}, false, nil
	}
	if err != nil {
		return domain.Task{}, false, err
	}
	t.CreatedAt = created
	if len(labels) > 0 {
		if err := json.Unmarshal(labels, &t.Labels); err != nil {
			return domain.Task{}, false, fmt.Errorf("task %s labels: %w", id, err)
		}
	}
	return t, true, nil
}

// PutStageRun implements Registry. Upsert by PK (run_id, stage, attempt,
// started_at): retried activities re-write their own row (R4).
func (r *PostgresRegistry) PutStageRun(ctx context.Context, s domain.StageRun) error {
	cost, err := json.Marshal(s.Cost)
	if err != nil {
		return err
	}
	_, err = r.pool.Exec(ctx, `
		INSERT INTO stage_runs (run_id, stage, attempt, status, cost, error, started_at, ended_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (run_id, stage, attempt, started_at) DO UPDATE SET
			status   = EXCLUDED.status,
			cost     = EXCLUDED.cost,
			error    = EXCLUDED.error,
			ended_at = EXCLUDED.ended_at`,
		s.RunID, s.Stage, s.Attempt, string(s.Status), cost, s.Error,
		s.StartedAt, nullTime(s.EndedAt))
	return err
}

// PutDecision implements Registry: stores the decision and removes the run
// from the pending list atomically (a decision settles its approval request).
func (r *PostgresRegistry) PutDecision(ctx context.Context, runID string, d domain.ApprovalDecision) error {
	if err := d.Validate(); err != nil {
		return err
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO decisions (run_id, approved, feedback, decided_by, decided_at)
		VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (run_id) DO UPDATE SET
			approved   = EXCLUDED.approved,
			feedback   = EXCLUDED.feedback,
			decided_by = EXCLUDED.decided_by,
			decided_at = EXCLUDED.decided_at`,
		runID, d.Approved, d.Feedback, d.DecidedBy, orNow(d.DecidedAt)); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM pending_approvals WHERE run_id=$1`, runID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// PutRunOutcome implements Registry. Upsert by PK run_id; also mirrors the
// terminal status onto the task row (tasks.id is derivable from run_id since
// run id == WorkflowIDPrefix+"-"+taskID) and clears any pending request.
func (r *PostgresRegistry) PutRunOutcome(ctx context.Context, o domain.RunOutcome) error {
	if o.RunID == "" {
		return errors.New("run_outcome: run_id is required")
	}
	outcome, err := json.Marshal(o)
	if err != nil {
		return err
	}
	cost, err := json.Marshal(o.Cost)
	if err != nil {
		return err
	}
	taskID := TaskIDFromRunID(o.RunID)
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `
		INSERT INTO run_outcomes (run_id, task_id, status, cost, base_url, outcome)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (run_id) DO UPDATE SET
			task_id     = EXCLUDED.task_id,
			status      = EXCLUDED.status,
			cost        = EXCLUDED.cost,
			base_url    = EXCLUDED.base_url,
			outcome     = EXCLUDED.outcome,
			finished_at = now()`,
		o.RunID, taskID, string(o.Status), cost, o.BaseURL, outcome); err != nil {
		return err
	}
	if taskID != "" {
		if _, err := tx.Exec(ctx,
			`UPDATE tasks SET status=$2 WHERE id=$1`, taskID, string(o.Status)); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(ctx,
		`DELETE FROM pending_approvals WHERE run_id=$1`, o.RunID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ListPendingApprovals implements Registry: oldest first.
func (r *PostgresRegistry) ListPendingApprovals(ctx context.Context) ([]domain.ApprovalRequest, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT run_id, task_id, base_url, summary,
		       brief, screenshot_path, qa_passed, qa_total, cost_rubles, attempts
		FROM pending_approvals
		ORDER BY created_at ASC, run_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []domain.ApprovalRequest
	for rows.Next() {
		var a domain.ApprovalRequest
		if err := rows.Scan(&a.RunID, &a.TaskID, &a.BaseURL, &a.Summary,
			&a.Brief, &a.ScreenshotPath, &a.QAPassed, &a.QATotal,
			&a.CostRubles, &a.Attempts); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---- extras beyond the frozen interface (API / approval queue) ----------------

// EnqueuePending records a run as awaiting approval (upsert by run_id — the
// RequestApproval activity may re-fire on retry; first created_at wins).
// Mirrors Mem.EnqueuePending so WP-7 can target either backend.
func (r *PostgresRegistry) EnqueuePending(ctx context.Context, a domain.ApprovalRequest) error {
	_, err := r.pool.Exec(ctx, `
		INSERT INTO pending_approvals (run_id, task_id, base_url, summary,
		                               brief, screenshot_path, qa_passed, qa_total, cost_rubles, attempts)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (run_id) DO UPDATE SET
			base_url        = EXCLUDED.base_url,
			summary         = EXCLUDED.summary,
			brief           = EXCLUDED.brief,
			screenshot_path = EXCLUDED.screenshot_path,
			qa_passed       = EXCLUDED.qa_passed,
			qa_total        = EXCLUDED.qa_total,
			cost_rubles     = EXCLUDED.cost_rubles,
			attempts        = EXCLUDED.attempts`,
		a.RunID, a.TaskID, a.BaseURL, a.Summary,
		a.Brief, a.ScreenshotPath, a.QAPassed, a.QATotal, a.CostRubles, a.Attempts)
	return err
}

// DeleteTask removes a task row — the compensating write when workflow start
// fails right after intake ("transactional cancellation" of the intake).
func (r *PostgresRegistry) DeleteTask(ctx context.Context, id string) error {
	_, err := r.pool.Exec(ctx, `DELETE FROM tasks WHERE id=$1`, id)
	return err
}

// TaskRow is a task joined with its lifecycle status for list endpoints.
type TaskRow struct {
	Task   domain.Task `json:"task"`
	Status string      `json:"status"`
	RunID  string      `json:"run_id"`
}

// ListTasks returns all tasks, newest first.
func (r *PostgresRegistry) ListTasks(ctx context.Context) ([]TaskRow, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT id, brief, kind, labels, status, created_at
		FROM tasks
		ORDER BY created_at DESC, id DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskRow
	for rows.Next() {
		var (
			tr     TaskRow
			labels []byte
		)
		if err := rows.Scan(&tr.Task.ID, &tr.Task.Brief, &tr.Task.Kind,
			&labels, &tr.Status, &tr.Task.CreatedAt); err != nil {
			return nil, err
		}
		if len(labels) > 0 {
			if err := json.Unmarshal(labels, &tr.Task.Labels); err != nil {
				return nil, err
			}
		}
		tr.RunID = RunIDForTaskID(tr.Task.ID)
		out = append(out, tr)
	}
	return out, rows.Err()
}

// RunDetail is the registry projection of one run, for GET /api/runs/{run_id}.
type RunDetail struct {
	TaskID   string                   `json:"task_id"`
	Status   string                   `json:"status,omitempty"`
	Stages   []domain.StageRun        `json:"stages,omitempty"`
	Outcome  *domain.RunOutcome       `json:"outcome,omitempty"`
	Decision *domain.ApprovalDecision `json:"decision,omitempty"`
	Pending  *domain.ApprovalRequest  `json:"pending_approval,omitempty"`

	decisionBuf domain.ApprovalDecision // scan scratch for Decision
	pendingBuf  domain.ApprovalRequest  // scan scratch for Pending
}

// GetRun assembles the registry side of a run. found=false when no registry
// row mentions the run id at all (Temporal may still know it — the API
// answers with both views; Temporal is the truth).
func (r *PostgresRegistry) GetRun(ctx context.Context, runID string) (RunDetail, bool, error) {
	var (
		d       RunDetail
		found   bool
		outcome []byte
	)
	err := r.pool.QueryRow(ctx, `
		SELECT task_id, status, outcome FROM run_outcomes WHERE run_id=$1`, runID).
		Scan(&d.TaskID, &d.Status, &outcome)
	switch {
	case err == nil:
		found = true
		var o domain.RunOutcome
		if err := json.Unmarshal(outcome, &o); err != nil {
			return RunDetail{}, false, fmt.Errorf("run %s outcome: %w", runID, err)
		}
		d.Outcome = &o
	case !errors.Is(err, pgx.ErrNoRows):
		return RunDetail{}, false, err
	}

	rows, err := r.pool.Query(ctx, `
		SELECT stage, attempt, status, cost, error, started_at, ended_at
		FROM stage_runs WHERE run_id=$1
		ORDER BY started_at ASC, stage ASC, attempt ASC`, runID)
	if err != nil {
		return RunDetail{}, false, err
	}
	for rows.Next() {
		var (
			s     domain.StageRun
			cost  []byte
			ended *time.Time
		)
		if err := rows.Scan(&s.Stage, &s.Attempt, &s.Status, &cost,
			&s.Error, &s.StartedAt, &ended); err != nil {
			rows.Close()
			return RunDetail{}, false, err
		}
		s.RunID = runID
		if len(cost) > 0 {
			if err := json.Unmarshal(cost, &s.Cost); err != nil {
				rows.Close()
				return RunDetail{}, false, fmt.Errorf("run %s stage cost: %w", runID, err)
			}
		}
		if ended != nil {
			s.EndedAt = *ended
		}
		d.Stages = append(d.Stages, s)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return RunDetail{}, false, err
	}
	rows.Close()
	if len(d.Stages) > 0 {
		found = true
	}

	err = r.pool.QueryRow(ctx, `
		SELECT approved, feedback, decided_by, decided_at
		FROM decisions WHERE run_id=$1`, runID).
		Scan(&d.decisionBuf.Approved, &d.decisionBuf.Feedback,
			&d.decisionBuf.DecidedBy, &d.decisionBuf.DecidedAt)
	switch {
	case err == nil:
		found = true
		dd := d.decisionBuf
		d.Decision = &dd
	case !errors.Is(err, pgx.ErrNoRows):
		return RunDetail{}, false, err
	}

	err = r.pool.QueryRow(ctx, `
		SELECT run_id, task_id, base_url, summary,
		       brief, screenshot_path, qa_passed, qa_total, cost_rubles, attempts
		FROM pending_approvals WHERE run_id=$1`, runID).
		Scan(&d.pendingBuf.RunID, &d.pendingBuf.TaskID,
			&d.pendingBuf.BaseURL, &d.pendingBuf.Summary,
			&d.pendingBuf.Brief, &d.pendingBuf.ScreenshotPath,
			&d.pendingBuf.QAPassed, &d.pendingBuf.QATotal,
			&d.pendingBuf.CostRubles, &d.pendingBuf.Attempts)
	switch {
	case err == nil:
		found = true
		if d.TaskID == "" {
			d.TaskID = d.pendingBuf.TaskID
		}
		p := d.pendingBuf
		d.Pending = &p
	case !errors.Is(err, pgx.ErrNoRows):
		return RunDetail{}, false, err
	}
	return d, found, nil
}

// ---- helpers -----------------------------------------------------------------

// RunIDForTaskID maps a task id to its deterministic workflow/run id.
func RunIDForTaskID(taskID string) string {
	return orchestrator.WorkflowIDPrefix + "-" + taskID
}

// TaskIDFromRunID inverts RunIDForTaskID; "" when the run id has no prefix.
func TaskIDFromRunID(runID string) string {
	p := orchestrator.WorkflowIDPrefix + "-"
	if strings.HasPrefix(runID, p) {
		return strings.TrimPrefix(runID, p)
	}
	return ""
}

func orNow(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC()
	}
	return t
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t
}
