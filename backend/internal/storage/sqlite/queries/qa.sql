-- name: InsertQARun :exec
INSERT INTO qa_run (id, session_id, pr_url, target_sha, trigger_source, status, verdict, scenarios, failure_reason, created_at, qa_session_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: SetQARunSession :execrows
UPDATE qa_run SET qa_session_id = ? WHERE id = ? AND status = 'running';

-- name: GetQARun :one
SELECT id, session_id, pr_url, target_sha, trigger_source, status, verdict, scenarios, failure_reason, created_at, ended_at, qa_session_id
FROM qa_run WHERE id = ?;

-- name: ListQARunsBySession :many
SELECT id, session_id, pr_url, target_sha, trigger_source, status, verdict, scenarios, failure_reason, created_at, ended_at, qa_session_id
FROM qa_run WHERE session_id = ? ORDER BY created_at DESC, id DESC;

-- name: ListRunningQARuns :many
SELECT id, session_id, pr_url, target_sha, trigger_source, status, verdict, scenarios, failure_reason, created_at, ended_at, qa_session_id
FROM qa_run WHERE status = 'running' ORDER BY created_at ASC, id ASC;

-- name: CompleteQARun :execrows
UPDATE qa_run SET status = 'complete', verdict = ?, scenarios = ?, ended_at = ?
WHERE id = ? AND status = 'running';

-- name: FailQARun :execrows
UPDATE qa_run SET status = 'failed', failure_reason = ?, ended_at = ?
WHERE id = ? AND status = 'running';
