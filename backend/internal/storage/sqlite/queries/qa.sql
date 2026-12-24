-- name: InsertQARun :exec
INSERT INTO qa_run (id, session_id, pr_url, target_sha, trigger_source, status, verdict, scenarios, failure_reason, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: GetQARun :one
SELECT id, session_id, pr_url, target_sha, trigger_source, status, verdict, scenarios, failure_reason, created_at, ended_at
FROM qa_run WHERE id = ?;

-- name: ListQARunsBySession :many
SELECT id, session_id, pr_url, target_sha, trigger_source, status, verdict, scenarios, failure_reason, created_at, ended_at
FROM qa_run WHERE session_id = ? ORDER BY created_at DESC, id DESC;

-- name: CompleteQARun :execrows
UPDATE qa_run SET status = 'complete', verdict = ?, scenarios = ?, ended_at = ?
WHERE id = ? AND status = 'running';

-- name: FailQARun :execrows
UPDATE qa_run SET status = 'failed', failure_reason = ?, ended_at = ?
WHERE id = ? AND status = 'running';
