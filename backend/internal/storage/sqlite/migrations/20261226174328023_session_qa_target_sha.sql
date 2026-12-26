-- +goose Up
-- Immutable launch input. A detached session must not fall back to a branch
-- during recovery, including when a daemon died before linking its run.
ALTER TABLE sessions ADD COLUMN qa_target_sha TEXT NOT NULL DEFAULT '';
UPDATE sessions SET qa_target_sha = (
    SELECT target_sha FROM qa_run WHERE qa_session_id = sessions.id
    ORDER BY created_at DESC, id DESC LIMIT 1
) WHERE review_only AND id IN (SELECT qa_session_id FROM qa_run WHERE qa_session_id != '');

-- +goose Down
ALTER TABLE sessions DROP COLUMN qa_target_sha;
