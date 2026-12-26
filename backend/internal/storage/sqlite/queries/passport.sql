-- name: RecordPassportHead :exec
INSERT OR IGNORE INTO passport_head(pr_url, head_sha, session_id, through_seq)
SELECT url, lower(head_sha), session_id,
    COALESCE((SELECT max(seq) FROM passport_event WHERE session_id = pr.session_id), 0)
FROM pr WHERE url = ? AND head_sha <> '';

-- name: RecordPassportMerge :exec
INSERT OR IGNORE INTO passport_merge(pr_url, head_sha, actor) VALUES (?, ?, ?);

-- name: RecordPassportReview :exec
INSERT OR IGNORE INTO passport_review(pr_url, review_id, target_sha, author, state)
VALUES (?, ?, ?, ?, ?);

-- name: ListPassportHeads :many
SELECT * FROM passport_head WHERE pr_url = ? ORDER BY rowid;

-- name: ListPassportEvents :many
SELECT e.* FROM passport_event e
WHERE e.session_id IN (SELECT ph.session_id FROM passport_head ph WHERE ph.pr_url = sqlc.arg(url)) AND e.seq <= (SELECT max(h.through_seq) FROM passport_head h
    WHERE h.pr_url = sqlc.arg(url) AND h.session_id = e.session_id)
ORDER BY e.seq;

-- name: ListPassportReviews :many
SELECT * FROM passport_review WHERE pr_url = ? ORDER BY rowid;

-- name: ListPassportAOReviews :many
SELECT id, harness, target_sha, status, verdict FROM review_run WHERE pr_url = ? ORDER BY created_at, id;

-- name: PassportMergeActor :one
SELECT actor FROM passport_merge WHERE pr_url = ? AND head_sha = ?;

-- name: ListPassportUsage :many
SELECT DISTINCT b.session_id, u.model_id, u.billing_provider_id FROM model_usage_events u
JOIN usage_bindings b ON b.id = u.binding_id
WHERE b.session_id IN (SELECT session_id FROM passport_head WHERE pr_url = ?)
AND u.billing_provider_source = 'observed' AND u.usage_measurement_kind = 'native_reported'
ORDER BY b.session_id, u.model_id, u.billing_provider_id;

-- A rename can reconcile two already tracked URLs. In that case the
-- earliest boundary wins, even when it had no configuration evidence.
-- name: MovePRAliasPassportHeads :exec
INSERT INTO passport_head (pr_url, head_sha, session_id, through_seq)
SELECT CAST(sqlc.arg(canonical_url) AS TEXT), old.head_sha, old.session_id, old.through_seq
FROM passport_head AS old WHERE old.pr_url = sqlc.arg(previous_url) ORDER BY old.rowid
ON CONFLICT (pr_url, head_sha, session_id) DO UPDATE SET
    through_seq = min(passport_head.through_seq, excluded.through_seq);

-- name: DeletePRAliasPassportHeads :exec
DELETE FROM passport_head WHERE pr_url = ?;

-- name: MovePRAliasPassportReviews :exec
UPDATE OR IGNORE passport_review SET pr_url = sqlc.arg(canonical_url) WHERE pr_url = sqlc.arg(previous_url);

-- name: DeletePRAliasPassportReviews :exec
DELETE FROM passport_review WHERE pr_url = ?;

-- name: MovePRAliasPassportMerges :exec
UPDATE OR IGNORE passport_merge SET pr_url = sqlc.arg(canonical_url) WHERE pr_url = sqlc.arg(previous_url);

-- name: DeletePRAliasPassportMerges :exec
DELETE FROM passport_merge WHERE pr_url = ?;
