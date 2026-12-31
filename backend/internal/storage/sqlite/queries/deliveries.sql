-- name: CreateReport :one
INSERT INTO deliveries (
    id, session_id, project_id, state, note, message, created_at, available_at,
    settlement_deadline, repeat_count, recipient_session_id, worker_claim, wait_condition, wait_until
)
-- Bind at emission, before a busy recipient can disappear. Never infer a
-- destination from a future orchestrator when the original is ambiguous.
VALUES (sqlc.arg(id), sqlc.arg(session_id), sqlc.arg(project_id), sqlc.arg(state),
    sqlc.arg(note), sqlc.arg(message), sqlc.arg(created_at), sqlc.arg(available_at),
    sqlc.arg(settlement_deadline), sqlc.arg(repeat_count),
    (SELECT min(id) FROM sessions WHERE project_id = sqlc.arg(project_id)
     AND kind = 'orchestrator' AND NOT is_terminated AND activity_state <> 'exited'
     GROUP BY project_id HAVING count(*) = 1),
    sqlc.arg(worker_claim), sqlc.arg(wait_condition), sqlc.narg(wait_until))
ON CONFLICT(id) DO NOTHING
RETURNING *;

-- name: CreateReportOutput :exec
INSERT INTO report_outputs (report_id, position, kind, reference, label)
VALUES (?, ?, ?, ?, ?);

-- name: GetReport :one
SELECT * FROM deliveries WHERE id = ?;

-- name: ListReportOutputs :many
SELECT * FROM report_outputs WHERE report_id = ? ORDER BY position;

-- name: ListReportsBySession :many
SELECT * FROM deliveries WHERE session_id = ?
ORDER BY created_at, CASE WHEN state = 'checkpoint' AND worker_claim = '' AND note GLOB 'ao-progress/v1 *' THEN rowid END, id;

-- name: ListReportedPRURLs :many
SELECT o.reference FROM report_outputs o
JOIN deliveries r ON r.id = o.report_id
WHERE r.session_id = ? AND o.kind = 'pr_created'
ORDER BY r.created_at, r.id, o.position;

-- name: ListReportsByProject :many
SELECT * FROM deliveries WHERE project_id = ?
ORDER BY created_at, CASE WHEN state = 'checkpoint' AND worker_claim = '' AND note GLOB 'ao-progress/v1 *' THEN rowid END, id;

-- name: ListPendingDeliveryProjects :many
-- Pull-semantics drain pass: every project currently holding unread report
-- rows, once each. Availability plays no part - under pull semantics every
-- unread row is due; the recipient's activity state decides when the drain
-- actually injects.
SELECT DISTINCT project_id FROM deliveries
WHERE kind = 'report' AND delivery_state = 'pending'
ORDER BY project_id;

-- name: MarkRecipientlessPendingReports :many
-- Stamp why a project's unread report rows are not being delivered (fork
-- issue #541): a drain pass with no live recipient leaves the rows unread
-- under pull semantics, and this records that on the rows themselves, so the
-- API and the board show a recipient-less wait immediately instead of an
-- unlabeled one. Absence is never terminal: a later claim clears last_error,
-- so the label never survives a real attempt. A repeat stamp with the same
-- reason touches no rows.
UPDATE deliveries
SET last_error = sqlc.arg(reason)
WHERE project_id = sqlc.arg(project_id) AND kind = 'report'
  AND delivery_state = 'pending'
  AND (last_error IS NULL OR last_error <> sqlc.arg(reason))
RETURNING *;

-- name: MarkUnroutableReports :exec
UPDATE deliveries
SET last_error = CASE WHEN recipient_session_id IS NULL THEN 'original report recipient unknown'
                      ELSE 'waiting for original orchestrator ' || recipient_session_id END
WHERE project_id = sqlc.arg(project_id) AND kind = 'report' AND delivery_state = 'pending'
  AND (recipient_session_id IS NULL OR recipient_session_id <> sqlc.arg(recipient))
  AND last_error IN ('', 'project has no active orchestrator');

-- name: ListPendingReportsByProjectSchedule :many
-- The empty filter is reserved for project-wide retirement on archive.
SELECT * FROM deliveries
WHERE project_id = sqlc.arg(project_id) AND delivery_state = 'pending'
  AND (CAST(sqlc.arg(recipient) AS TEXT) = '' OR recipient_session_id = sqlc.arg(recipient))
ORDER BY available_at, created_at, id
LIMIT sqlc.arg(row_limit);

-- name: AssignPendingReportsToBatch :exec
UPDATE deliveries
SET delivery_batch_id = sqlc.arg(delivery_batch_id)
WHERE project_id = sqlc.arg(project_id) AND delivery_state = 'pending'
  AND (CAST(sqlc.arg(recipient) AS TEXT) = '' OR recipient_session_id = sqlc.arg(recipient))
  AND delivery_batch_id = '';

-- name: ClaimPendingReportsByBatch :many
UPDATE deliveries
SET delivery_state = 'claimed', claim_token = sqlc.arg(claim_token),
    claimed_at = sqlc.arg(claimed_at), delivery_attempts = delivery_attempts + 1,
    last_error = ''
WHERE project_id = sqlc.arg(project_id) AND delivery_state = 'pending'
  AND (CAST(sqlc.arg(recipient) AS TEXT) = '' OR recipient_session_id = sqlc.arg(recipient))
  AND delivery_batch_id = sqlc.arg(delivery_batch_id)
RETURNING *;

-- name: AcknowledgeReportBatch :many
UPDATE deliveries
SET delivery_state = 'acknowledged', acknowledged_at = sqlc.arg(acknowledged_at)
WHERE project_id = sqlc.arg(project_id) AND delivery_state = 'claimed'
  AND claim_token = sqlc.arg(claim_token)
RETURNING *;

-- name: ReleaseReportBatch :many
UPDATE deliveries
SET delivery_state = 'pending', available_at = min(available_at, sqlc.arg(available_at)),
    claim_token = '', claimed_at = NULL, last_error = sqlc.arg(last_error)
WHERE project_id = sqlc.arg(project_id) AND delivery_state = 'claimed'
  AND claim_token = sqlc.arg(claim_token)
RETURNING *;

-- name: FailClaimedReportBatch :many
-- Terminal outcome of a delivery whose target held the text in its message
-- queue (fork issue #205): the batch is retired as stale with the reason in
-- last_error instead of returning to pending, so no retry re-appends the same
-- content to the queue. Stale is the ledger's only terminal state; the stale
-- expiry query never touches claimed rows, so this fences like the ack path.
UPDATE deliveries
SET delivery_state = 'stale', claim_token = '', claimed_at = NULL,
    last_error = sqlc.arg(last_error)
WHERE project_id = sqlc.arg(project_id) AND delivery_state = 'claimed'
  AND claim_token = sqlc.arg(claim_token)
RETURNING *;

-- name: ExpireStalePendingReports :many
-- Terminal expiry of the delivery ledger: pending report rows older than the
-- cutoff stop waiting for a safe-point drain forever and stay readable as
-- stale. Claims in flight are untouched; their own attempt fences them.
-- (ASCII-only comment: a unicode dash here breaks sqlc v1.31.1 query parsing.)
-- RETURNING * feeds the delivery-events journal (expired cause per row); the
-- stamped last_error is the terminal sweep's readable cause.
UPDATE deliveries
SET delivery_state = 'stale',
    last_error = 'expired unread past the delivery ledger window'
WHERE kind = 'report' AND delivery_state = 'pending'
  AND created_at < sqlc.arg(cutoff)
RETURNING *;

-- name: SupersedeSessionPendingReports :many
-- Retires a worker's undelivered reports terminally when a new prompt reaches
-- the session (fork issue #240): the reports describe the previous task, and
-- delivering them after a fresh instruction would present stale work as
-- current status. Split into pending and claimed queries so the journal
-- records the precise from-state per row. Claimed rows retire too: a claim
-- released by a failed drain or restart requeue would otherwise return to
-- pending and deliver after the new prompt. The in-flight attempt's
-- token-fenced ack becomes a no-op, which the coordinator reports as
-- a lost claim instead of passing as success.
UPDATE deliveries
SET delivery_state = 'stale', claim_token = '', claimed_at = NULL,
    last_error = sqlc.arg(reason)
WHERE session_id = sqlc.arg(session_id)
  AND kind = 'report'
  AND delivery_state = 'pending'
RETURNING *;

-- name: SupersedeSessionClaimedReports :many
UPDATE deliveries
SET delivery_state = 'stale', claim_token = '', claimed_at = NULL,
    last_error = sqlc.arg(reason)
WHERE session_id = sqlc.arg(session_id)
  AND kind = 'report'
  AND delivery_state = 'claimed'
RETURNING *;

-- name: GetReportInterrupt :one
SELECT last_interrupted_at FROM report_worker_interrupts WHERE session_id = ?;

-- name: PutReportInterrupt :exec
INSERT INTO report_worker_interrupts (session_id, last_interrupted_at)
VALUES (?, ?)
ON CONFLICT(session_id) DO UPDATE SET last_interrupted_at = excluded.last_interrupted_at;

-- name: RequeueClaimedReports :many
-- RETURNING * feeds the delivery-events journal (restart_requeue per row).
UPDATE deliveries
SET delivery_state = 'pending', claim_token = '', claimed_at = NULL,
    last_error = 'delivery claim recovered after daemon restart'
WHERE delivery_state = 'claimed'
RETURNING *;

-- name: ListStuckDeliveryCandidates :many
-- Read-only visibility sweep for stuck deliveries (fork issue #211): report
-- rows past the stuck threshold (attempts or age) plus every terminal stale
-- row, grouped by (project, cause) in the service. No delivery state changes.
-- Claimed rows stay in the sweep: a claim in flight is undelivered work, and
-- dropping it would let the sweep resolve an open incident mid-delivery,
-- which the source-key dedupe would then never re-open.
SELECT id, session_id, project_id, delivery_state, delivery_attempts, last_error, created_at
FROM deliveries
WHERE kind = 'report'
  AND delivery_state IN ('pending', 'claimed', 'stale')
  AND (
    delivery_state = 'stale'
    OR delivery_attempts >= sqlc.arg(min_attempts)
    OR created_at <= sqlc.arg(age_cutoff)
  )
ORDER BY project_id, created_at, id;

-- name: ListProgressReports :many
-- Only the explicit protocol and its durable deadline notices participate.
SELECT * FROM deliveries
WHERE kind = 'report' AND state = 'checkpoint' AND worker_claim = '' AND note GLOB 'ao-progress/v1 *'
ORDER BY session_id, created_at, rowid;
