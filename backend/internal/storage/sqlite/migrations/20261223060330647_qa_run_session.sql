-- +goose Up
-- qa_session_id is the QA worker session started for a pass. Empty means no
-- session was ever recorded: the daemon stopped between recording the pass
-- and starting its session, so reconcile ends such a pass as failed.
ALTER TABLE qa_run ADD COLUMN qa_session_id TEXT NOT NULL DEFAULT '';

CREATE INDEX qa_run_session_idx ON qa_run (qa_session_id) WHERE qa_session_id != '';

-- +goose Down
DROP INDEX IF EXISTS qa_run_session_idx;
ALTER TABLE qa_run DROP COLUMN qa_session_id;
