-- name: UpsertReview :exec
INSERT INTO review (id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (session_id, harness) DO UPDATE SET
    project_id = excluded.project_id,
    pr_url = excluded.pr_url,
    reviewer_handle_id = excluded.reviewer_handle_id,
    agent_session_id = CASE WHEN excluded.agent_session_id != '' THEN excluded.agent_session_id ELSE review.agent_session_id END,
    reviewer_activity_state = CASE WHEN excluded.reviewer_activity_state != '' THEN excluded.reviewer_activity_state ELSE review.reviewer_activity_state END,
    reviewer_launch_id = CASE WHEN excluded.reviewer_launch_id != '' THEN excluded.reviewer_launch_id ELSE review.reviewer_launch_id END,
	interface_mode = excluded.interface_mode,
	provider_conversation_id = CASE WHEN excluded.provider_conversation_id != '' THEN excluded.provider_conversation_id ELSE review.provider_conversation_id END,
	controller_generation = CASE WHEN excluded.controller_generation != '' THEN excluded.controller_generation ELSE review.controller_generation END,
	controller_error = excluded.controller_error,
    is_archived = excluded.is_archived,
    updated_at = excluded.updated_at;

-- name: GetReviewBySession :one
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE session_id = ? ORDER BY updated_at DESC, created_at DESC, id DESC LIMIT 1;

-- name: GetReviewBySessionAndHarness :one
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE session_id = ? AND harness = ?;

-- name: GetReviewByID :one
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE id = ?;

-- name: ListReviewsBySession :many
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE session_id = ? ORDER BY updated_at DESC, created_at DESC, id DESC;

-- name: ListLiveReviewerHandles :many
-- Every review row that currently owns a live TUI reviewer pane, across the
-- whole daemon: reviewer processes have no session row of their own (their
-- identity is this table's reviewer_handle_id), and a reviewer outlives the
-- worker that spawned it, so this is the only way to find one that survived
-- its worker's death.
SELECT id, session_id, harness, reviewer_handle_id
FROM review WHERE reviewer_handle_id != '';

-- name: SetReviewInterfaceMode :execrows
UPDATE review SET interface_mode = ?, reviewer_handle_id = CASE WHEN ? = 'chat' THEN '' ELSE reviewer_handle_id END,
    provider_conversation_id = CASE WHEN ? = 'tui' THEN '' ELSE provider_conversation_id END,
    controller_generation = CASE WHEN ? = 'chat' THEN '' ELSE controller_generation END,
    controller_error = '', updated_at = ? WHERE id = ?;

-- name: RestoreReviewLaunchState :execrows
UPDATE review SET pr_url = ?, interface_mode = ?, reviewer_handle_id = ?, agent_session_id = ?,
    reviewer_activity_state = ?, reviewer_launch_id = ?, provider_conversation_id = ?,
    controller_generation = ?, controller_error = ?, is_archived = ?, updated_at = ? WHERE id = ?;

-- name: ClaimReviewChatController :execrows
UPDATE review SET provider_conversation_id = ?, controller_generation = ?, controller_error = '', updated_at = ?
WHERE id = ? AND interface_mode = 'chat' AND is_archived = FALSE;

-- name: RecordReviewChatControllerError :execrows
UPDATE review SET controller_error = ?, updated_at = ? WHERE id = ? AND interface_mode = 'chat' AND is_archived = FALSE;

-- name: ClearReviewChatController :execrows
UPDATE review SET controller_generation = '', updated_at = ? WHERE id = ? AND interface_mode = 'chat' AND is_archived = FALSE;

-- name: ListRecoverableChatReviews :many
SELECT id, session_id, project_id, harness, pr_url, reviewer_handle_id, agent_session_id, reviewer_activity_state, reviewer_launch_id, interface_mode, provider_conversation_id, controller_generation, controller_error, is_archived, created_at, updated_at
FROM review WHERE interface_mode = 'chat' AND is_archived = FALSE AND provider_conversation_id != '' ORDER BY updated_at, id;

-- name: ClearReviewerHandle :exec
UPDATE review SET reviewer_handle_id = '', updated_at = CURRENT_TIMESTAMP WHERE session_id = ?;

-- name: ClearReviewerHandleByHarness :exec
UPDATE review SET reviewer_handle_id = '', updated_at = CURRENT_TIMESTAMP WHERE session_id = ? AND harness = ?;

-- name: UpdateReviewAgentSessionID :execrows
UPDATE review SET agent_session_id = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?;

-- name: UpdateReviewActivity :execrows
UPDATE review SET
    agent_session_id = CASE WHEN ? != '' THEN ? ELSE agent_session_id END,
    reviewer_activity_state = CASE WHEN ? != '' THEN ? ELSE reviewer_activity_state END,
    updated_at = CURRENT_TIMESTAMP
WHERE id = ?
  AND ((? != '' AND reviewer_launch_id = ?)
    OR (? = '' AND reviewer_launch_id = ''));

-- name: InsertReviewRun :exec
INSERT INTO review_run (id, review_id, session_id, batch_id, harness, trigger_source, pr_url, target_sha, status, verdict, body, github_review_id, created_at, auto_inject_review, pickup_wait_since)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP);

-- name: UpdateReviewRunResult :execrows
UPDATE review_run SET status = ?, verdict = ?, body = ?, findings = ?, github_review_id = ?, github_review_state = '', auto_inject_review = ? WHERE id = ? AND status = 'running';

-- name: UpdateReviewRunPublication :execrows
UPDATE review_run SET
    publish_state = ?,
    github_review_id = CASE WHEN ? != '' THEN ? ELSE github_review_id END,
    github_review_state = CASE WHEN ? != '' THEN ? ELSE github_review_state END,
    publish_error = ?
WHERE id = ?;

-- name: IncrementReviewRunPublishAttempts :one
-- Issue #407: count one more provider POST against the run's automatic
-- recovery budget. RETURNING keeps the count exact under the publish mutex
-- without a second read.
UPDATE review_run SET publish_attempts = publish_attempts + 1
WHERE id = ?
RETURNING publish_attempts;

-- name: ListReviewRunsForPublicationRecovery :many
-- Candidate set for the bounded automatic recovery pass of fork issue #407:
-- completed runs with a saved verdict whose publication outcome is unknown.
-- Runs past their POST budget stay listed: the pass reconciles them (a found
-- review is still proof) and refreshes the exhaustion reason, and the budget
-- gate in the service is what denies another POST.
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, github_review_state, publish_attempts, started_at, pickup_wait_since, findings, publish_state, publish_error
FROM review_run
WHERE status = 'complete' AND verdict != ''
  AND publish_state IN ('uncertain', 'publishing')
ORDER BY created_at ASC, id ASC;

-- name: ListReviewRunsForDelivery :many
-- Candidate set for the undelivered-verdict retry pass (fork issue #539):
-- completed runs with a saved verdict that no worker nudge has reached yet.
-- Staleness and the session's auto-inject policy are re-checked at delivery
-- time, so the pass stays a work list, not a delivery decision.
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, github_review_state, publish_attempts, started_at, pickup_wait_since, findings, publish_state, publish_error
FROM review_run
WHERE status = 'complete' AND verdict != '' AND delivered_at IS NULL AND auto_inject_review = 1
ORDER BY created_at ASC, id ASC;

-- name: SupersedeStaleRunningReviewRuns :execrows
UPDATE review_run SET status = 'failed', body = ? WHERE session_id = ? AND pr_url = ? AND target_sha != ? AND status = 'running' AND verdict = '';

-- name: CancelRunningReviewRunsBySession :execrows
UPDATE review_run SET status = 'cancelled', body = ? WHERE session_id = ? AND status = 'running' AND verdict = '';

-- name: CancelRunningReviewRunsBySessionAndHarness :execrows
UPDATE review_run SET status = 'cancelled', body = ? WHERE session_id = ? AND harness = ? AND status = 'running' AND verdict = '';

-- name: MarkReviewRunDelivered :execrows
UPDATE review_run SET status = 'delivered', delivered_at = ? WHERE id = ? AND status = 'complete' AND delivered_at IS NULL;

-- name: GetReviewRun :one
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, github_review_state, publish_attempts, started_at, pickup_wait_since, findings, publish_state, publish_error
FROM review_run WHERE id = ?;

-- name: GetReviewRunBySessionPRAndSHA :one
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, github_review_state, publish_attempts, started_at, pickup_wait_since, findings, publish_state, publish_error
FROM review_run WHERE session_id = ? AND pr_url = ? AND target_sha = ? ORDER BY created_at DESC LIMIT 1;

-- name: GetReviewRunBySessionPRSHAAndHarness :one
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, github_review_state, publish_attempts, started_at, pickup_wait_since, findings, publish_state, publish_error
FROM review_run WHERE session_id = ? AND pr_url = ? AND target_sha = ? AND harness = ? ORDER BY created_at DESC LIMIT 1;

-- name: ListReviewRunsBySession :many
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, github_review_state, publish_attempts, started_at, pickup_wait_since, findings, publish_state, publish_error
FROM review_run WHERE session_id = ? ORDER BY created_at DESC;

-- name: ListRunningReviewRunsBySession :many
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, github_review_state, publish_attempts, started_at, pickup_wait_since, findings, publish_state, publish_error
FROM review_run WHERE session_id = ? AND status = 'running' AND verdict = '' ORDER BY created_at DESC;

-- name: ListSessionsWithRunningReviewRuns :many
-- Candidate set for the daemon-startup orphan sweep: sessions whose review
-- runs still say running and need their carrier's liveness reconciled.
SELECT DISTINCT session_id FROM review_run WHERE status = 'running';

-- name: ListReviewRunsByBatch :many
SELECT id, review_id, session_id, harness, pr_url, target_sha, status, verdict, body, created_at, github_review_id, delivered_at, batch_id, auto_inject_review, trigger_source, github_review_state, publish_attempts, started_at, pickup_wait_since, findings, publish_state, publish_error
FROM review_run WHERE session_id = ? AND batch_id = ? ORDER BY created_at ASC, id ASC;

-- name: ListPublishedReviewGitHubIDsByPR :many
-- Provider review ids of every published AO review pass for one PR. Comments
-- under these reviews are AO's own published findings, not human feedback, so
-- read models must not count them as unresolved human review comments.
SELECT DISTINCT github_review_id FROM review_run
WHERE pr_url = ? AND github_review_id != '';

-- name: ListCurrentHeadReviewRunsBySession :many
-- AO review passes recorded against each PR's CURRENT head commit. Passes for
-- an earlier head are excluded here so a stale run can never decide the
-- session's Kanban column. The latest same-head pass per (pr, harness) wins,
-- so a superseded retry cannot outvote the rerun that replaced it.
SELECT review_run.id, review_run.harness, review_run.pr_url, review_run.status, review_run.verdict, review_run.created_at
FROM review_run
JOIN pr ON pr.url = review_run.pr_url
WHERE review_run.session_id = ?
  AND pr.head_sha != ''
  AND review_run.target_sha = pr.head_sha
  AND NOT EXISTS (
      SELECT 1
      FROM review_run newer
      WHERE newer.session_id = review_run.session_id
        AND newer.pr_url = review_run.pr_url
        AND newer.target_sha = review_run.target_sha
        AND newer.harness = review_run.harness
        AND (
            newer.created_at > review_run.created_at
            OR (newer.created_at = review_run.created_at AND newer.id > review_run.id)
        )
  );

-- name: ListCurrentHeadReviewRunsBySessions :many
-- Batch form of ListCurrentHeadReviewRunsBySession for session-list reads.
-- The latest same-head pass per (session, pr, harness) wins, so the board does
-- not read a superseded retry beside the run that replaced it.
WITH wanted_session AS (
    SELECT CAST(j.value AS TEXT) AS session_id
    FROM json_each(?) AS j
)
SELECT review_run.session_id, review_run.id, review_run.harness, review_run.pr_url, review_run.status, review_run.verdict, review_run.created_at
FROM review_run
JOIN pr ON pr.url = review_run.pr_url
JOIN wanted_session ON wanted_session.session_id = review_run.session_id
WHERE pr.head_sha != ''
  AND review_run.target_sha = pr.head_sha
  AND NOT EXISTS (
      SELECT 1
      FROM review_run newer
      WHERE newer.session_id = review_run.session_id
        AND newer.pr_url = review_run.pr_url
        AND newer.target_sha = review_run.target_sha
        AND newer.harness = review_run.harness
        AND (
            newer.created_at > review_run.created_at
            OR (newer.created_at = review_run.created_at AND newer.id > review_run.id)
        )
  );

-- name: FailUnsubmittedReviewBatchForChatTurn :exec
UPDATE review_run SET status = 'failed', body = 'reviewer Chat turn ended without submitting a result'
WHERE status = 'running' AND verdict = '' AND batch_id != ''
  AND EXISTS (
    SELECT 1 FROM conversation_turns AS turn
    JOIN conversation_messages AS message ON message.turn_id = turn.id AND message.conversation_id = turn.conversation_id
    JOIN review ON review.id = turn.handled_by_review_id
    WHERE turn.id = sqlc.arg(turn_id)
      AND turn.state IN ('completed', 'recovered', 'failed', 'interrupted', 'cancelled')
      AND turn.handled_by_review_id = review_run.review_id
      AND turn.controller_generation != '' AND turn.controller_generation = review.controller_generation
      AND review.interface_mode = 'chat'
      AND message.role = 'user' AND message.origin = 'daemon'
      AND message.client_message_id = 'review-batch:' || review_run.batch_id
  );

-- name: ArchiveReviewsBySession :exec
UPDATE review SET is_archived = TRUE, reviewer_handle_id = '', reviewer_launch_id = '',
    controller_generation = '', reviewer_activity_state = 'exited', updated_at = ? WHERE session_id = ?;

-- name: StartReviewRun :execrows
UPDATE review_run SET started_at = COALESCE(started_at, CURRENT_TIMESTAMP)
WHERE review_run.id = ? AND review_run.review_id = ? AND review_run.session_id = ? AND review_run.status = 'running'
  AND verdict = ''
  AND EXISTS (SELECT 1 FROM review WHERE review.id = review_run.review_id
      AND reviewer_launch_id = ? AND reviewer_launch_id != '' AND is_archived = 0);

-- name: FailUnstartedReviewRun :execrows
UPDATE review_run SET status = 'failed', body = ?
WHERE review_run.id = ? AND started_at IS NULL AND status = 'running' AND verdict = ''
  AND unixepoch(review_run.pickup_wait_since) IS unixepoch(sqlc.narg(wait_since))
  AND NOT EXISTS (
    SELECT 1 FROM review_run AS sibling
    WHERE sibling.review_id = review_run.review_id AND sibling.batch_id = review_run.batch_id
      AND sibling.batch_id != '' AND sibling.status = 'running' AND sibling.started_at IS NOT NULL
  );

-- name: FailSkippedReviewPickups :exec
UPDATE review_run SET status = 'failed', body = sqlc.arg(reason)
WHERE review_run.review_id = sqlc.arg(review_id) AND review_run.id != sqlc.arg(run_id)
  AND status = 'running' AND verdict = '' AND started_at IS NOT NULL
  AND batch_id != '' AND batch_id = (SELECT picked.batch_id FROM review_run AS picked WHERE picked.id = sqlc.arg(run_id));
