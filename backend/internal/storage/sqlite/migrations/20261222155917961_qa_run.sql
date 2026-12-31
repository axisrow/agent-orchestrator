-- +goose Up
CREATE TABLE qa_run (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL,
    pr_url TEXT NOT NULL,
    target_sha TEXT NOT NULL,
    trigger_source TEXT NOT NULL DEFAULT 'manual',
    status TEXT NOT NULL DEFAULT 'running',
    verdict TEXT NOT NULL DEFAULT '',
    scenarios TEXT NOT NULL DEFAULT '[]',
    failure_reason TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,
    ended_at TIMESTAMP
);

-- One pass holds a PR head at a time: a running pass, or one that judged the
-- commit. A blocked, failed or cancelled pass leaves the head free.
CREATE UNIQUE INDEX qa_run_holds_head
    ON qa_run (session_id, pr_url, target_sha)
    WHERE status = 'running' OR verdict IN ('passed', 'failed');

-- +goose Down
DROP TABLE qa_run;
