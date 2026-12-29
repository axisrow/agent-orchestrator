-- name: InsertBatchIntakeItem :execrows
INSERT INTO batch_intake_items (
    id, batch_id, project_id, spawn_client_request_id, prompt, session_id,
    status, attempt_count, claimed_at, lease_expires_at, finished_at,
    error_message, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (spawn_client_request_id) DO NOTHING;

-- name: GetBatchIntakeItem :one
SELECT id, batch_id, project_id, spawn_client_request_id, prompt, session_id,
    status, attempt_count, claimed_at, lease_expires_at, finished_at,
    error_message, created_at, updated_at
FROM batch_intake_items
WHERE id = ?;

-- name: GetBatchIntakeItemByClientRequest :one
SELECT id, batch_id, project_id, spawn_client_request_id, prompt, session_id,
    status, attempt_count, claimed_at, lease_expires_at, finished_at,
    error_message, created_at, updated_at
FROM batch_intake_items
WHERE spawn_client_request_id = ?;

-- name: ListBatchIntakeItems :many
SELECT id, batch_id, project_id, spawn_client_request_id, prompt, session_id,
    status, attempt_count, claimed_at, lease_expires_at, finished_at,
    error_message, created_at, updated_at
FROM batch_intake_items
WHERE batch_id = ?
ORDER BY created_at, id;

-- name: GetNextClaimableBatchIntakeItem :one
SELECT i.id, i.batch_id, i.project_id, i.spawn_client_request_id, i.prompt,
    i.session_id, i.status, i.attempt_count, i.claimed_at, i.lease_expires_at,
    i.finished_at, i.error_message, i.created_at, i.updated_at
FROM batch_intake_items i
JOIN projects p ON p.id = i.project_id
WHERE p.archived_at IS NULL
  AND (
      i.status = 'pending'
      OR (
          i.status = 'claimed'
          AND i.lease_expires_at IS NOT NULL
          AND i.lease_expires_at <= ?
      )
  )
ORDER BY i.created_at, i.id
LIMIT 1;

-- name: GetBatchIntakePlanFactsByItem :one
SELECT repository, revision, harness, provider, account, allowed_hosts,
    needs, spawn_issue, worktree, heavy, unknown_outcome
FROM batch_intake_plan_facts
WHERE item_id = ?;

-- name: ListBatchIntakePlanFactsByBatch :many
SELECT f.item_id, f.repository, f.revision, f.harness, f.provider, f.account,
    f.allowed_hosts, f.needs, f.spawn_issue, f.worktree, f.heavy,
    f.unknown_outcome
FROM batch_intake_plan_facts f
JOIN batch_intake_items i ON i.id = f.item_id
WHERE i.batch_id = ?;

-- name: ClaimBatchIntakeItem :execrows
UPDATE batch_intake_items
SET status = 'claimed', attempt_count = attempt_count + 1,
    claimed_at = ?, lease_expires_at = ?, error_message = NULL, updated_at = ?
WHERE id = ?
  AND (
      status = 'pending'
      OR (
          status = 'claimed'
          AND lease_expires_at IS NOT NULL
          AND lease_expires_at <= ?
      )
  );

-- name: CompleteBatchIntakeItem :execrows
UPDATE batch_intake_items
SET status = 'done', session_id = ?, finished_at = ?, claimed_at = NULL,
    lease_expires_at = NULL, error_message = NULL, updated_at = ?
WHERE id = ? AND status = 'claimed' AND attempt_count = ?;

-- name: FailBatchIntakeItem :execrows
UPDATE batch_intake_items
SET status = 'failed', finished_at = ?, claimed_at = NULL,
    lease_expires_at = NULL, error_message = ?, updated_at = ?
WHERE id = ? AND status = 'claimed' AND attempt_count = ?;

-- name: ReleaseExpiredBatchIntakeItemLeases :execrows
UPDATE batch_intake_items
SET status = 'pending', claimed_at = NULL, lease_expires_at = NULL,
    error_message = ?, updated_at = ?
WHERE status = 'claimed' AND lease_expires_at IS NOT NULL AND lease_expires_at <= ?;

-- name: MarkBatchIntakeItemStarted :execrows
UPDATE batch_intake_items
SET session_id = ?, updated_at = ?
WHERE id = ? AND status = 'claimed' AND attempt_count = ?;

-- name: ListClaimedBatchIntakeItemsWithSession :many
SELECT id, batch_id, project_id, spawn_client_request_id, prompt, session_id,
    status, attempt_count, claimed_at, lease_expires_at, finished_at,
    error_message, created_at, updated_at
FROM batch_intake_items
WHERE status = 'claimed' AND session_id IS NOT NULL
ORDER BY created_at, id;

-- name: ReleaseBatchIntakeItem :execrows
UPDATE batch_intake_items
SET status = 'pending', claimed_at = NULL, lease_expires_at = NULL,
    error_message = ?, updated_at = ?
WHERE id = ? AND status = 'claimed' AND attempt_count = ?;

-- name: ReleaseUnstartedBatchIntakeItemLeases :execrows
UPDATE batch_intake_items
SET status = 'pending', claimed_at = NULL, lease_expires_at = NULL,
    error_message = ?, updated_at = ?
WHERE status = 'claimed' AND session_id IS NULL;

-- name: InsertBatchIntakePlanFacts :execrows
INSERT INTO batch_intake_plan_facts (
    item_id, repository, revision, harness, provider, account,
    allowed_hosts, needs, spawn_issue, worktree, heavy, unknown_outcome
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (item_id) DO NOTHING;

-- name: RollupBatchIntakeItems :many
SELECT status, COUNT(*) AS item_count
FROM batch_intake_items
WHERE batch_id = ?
GROUP BY status;
