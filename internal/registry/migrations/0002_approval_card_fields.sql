-- Migration 0002 (WP-10): approval-card columns on pending_approvals.
-- The card is rendered from the queue row alone (tgbot/webui read path), so
-- the RequestApproval payload must be durable. All columns have defaults:
-- rows written before WP-10 stay valid and render the legacy card.
-- Idempotent: ADD COLUMN IF NOT EXISTS (R4 — re-apply is a no-op).

ALTER TABLE pending_approvals ADD COLUMN IF NOT EXISTS brief          text NOT NULL DEFAULT '';
ALTER TABLE pending_approvals ADD COLUMN IF NOT EXISTS screenshot_path text NOT NULL DEFAULT '';
ALTER TABLE pending_approvals ADD COLUMN IF NOT EXISTS qa_passed      integer NOT NULL DEFAULT 0;
ALTER TABLE pending_approvals ADD COLUMN IF NOT EXISTS qa_total       integer NOT NULL DEFAULT 0;
ALTER TABLE pending_approvals ADD COLUMN IF NOT EXISTS cost_rubles    double precision NOT NULL DEFAULT 0;
ALTER TABLE pending_approvals ADD COLUMN IF NOT EXISTS attempts       integer NOT NULL DEFAULT 0;
