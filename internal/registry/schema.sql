-- Initial schema for the Forge registry (Postgres projection).
-- WP-1 owns migrations from here on; this file is the v0 baseline.
-- Idempotency rule (architecture-review R4): stage runs upsert by
-- (run_id, stage, attempt).

CREATE TABLE IF NOT EXISTS tasks (
    id          text PRIMARY KEY,
    brief       text NOT NULL,
    kind        text NOT NULL DEFAULT '',
    labels      jsonb NOT NULL DEFAULT '{}',
    status      text NOT NULL DEFAULT 'received',
    created_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS stage_runs (
    run_id     text NOT NULL,
    stage      text NOT NULL,
    attempt    integer NOT NULL DEFAULT 0,
    status     text NOT NULL,             -- succeeded | failed
    cost       jsonb NOT NULL DEFAULT '{}',
    error      text NOT NULL DEFAULT '',
    started_at timestamptz NOT NULL,
    ended_at   timestamptz,
    PRIMARY KEY (run_id, stage, attempt, started_at)
);

CREATE TABLE IF NOT EXISTS run_outcomes (
    run_id      text PRIMARY KEY,
    task_id     text NOT NULL,
    status      text NOT NULL,
    cost        jsonb NOT NULL DEFAULT '{}',
    base_url    text NOT NULL DEFAULT '',
    outcome     jsonb NOT NULL,           -- full domain.RunOutcome
    finished_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS decisions (
    run_id     text PRIMARY KEY,
    approved   boolean NOT NULL,
    feedback   text NOT NULL DEFAULT '',
    decided_by text NOT NULL,
    decided_at timestamptz NOT NULL
);

CREATE TABLE IF NOT EXISTS pending_approvals (
    run_id    text PRIMARY KEY,
    task_id   text NOT NULL,
    base_url  text NOT NULL DEFAULT '',
    summary   text NOT NULL DEFAULT '',
    created_at timestamptz NOT NULL DEFAULT now()
);
-- WP-10: card fields (brief, screenshot_path, qa_passed, qa_total,
-- cost_rubles, attempts) are added by migration 0002_approval_card_fields.sql.

CREATE INDEX IF NOT EXISTS stage_runs_run_idx ON stage_runs (run_id);
CREATE INDEX IF NOT EXISTS pending_created_idx ON pending_approvals (created_at);
