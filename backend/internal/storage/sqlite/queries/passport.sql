-- name: RecordPassportHead :exec
INSERT OR IGNORE INTO passport_head(pr_url, head_sha, session_id, through_seq, usage_json)
SELECT url, lower(head_sha), session_id,
    COALESCE((SELECT max(seq) FROM passport_event WHERE session_id = pr.session_id), 0), ''
FROM pr WHERE url = sqlc.arg(url) AND head_sha <> ''
    AND lower(head_sha) = lower(sqlc.arg(observed_head));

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

-- If both URLs were tracked independently, retain the first observation
-- including its original usage snapshot even if through_seq is identical.
-- name: DropLaterPassportHeads :exec
DELETE FROM passport_head
WHERE passport_head.pr_url IN (sqlc.arg(canonical_url), sqlc.arg(previous_url))
AND EXISTS (
    SELECT 1 FROM passport_head earlier
    WHERE earlier.pr_url IN (sqlc.arg(canonical_url), sqlc.arg(previous_url))
      AND earlier.head_sha = passport_head.head_sha
      AND earlier.session_id = passport_head.session_id
      AND earlier.rowid < passport_head.rowid
);

-- name: MovePRAliasPassportHeads :exec
UPDATE passport_head SET pr_url = sqlc.arg(canonical_url) WHERE pr_url = sqlc.arg(previous_url);

-- name: MovePRAliasPassportReviews :exec
UPDATE OR IGNORE passport_review SET pr_url = sqlc.arg(canonical_url) WHERE pr_url = sqlc.arg(previous_url);

-- name: DeletePRAliasPassportReviews :exec
DELETE FROM passport_review WHERE pr_url = ?;

-- name: MovePRAliasPassportMerges :exec
UPDATE OR IGNORE passport_merge SET pr_url = sqlc.arg(canonical_url) WHERE pr_url = sqlc.arg(previous_url);

-- name: DeletePRAliasPassportMerges :exec
DELETE FROM passport_merge WHERE pr_url = ?;
