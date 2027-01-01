-- name: EnqueueCreatedPRClaim :exec
INSERT INTO created_pr_claims(session_id, pr_url) VALUES (?, ?)
ON CONFLICT(session_id, pr_url) DO NOTHING;

-- name: ListCreatedPRClaims :many
SELECT * FROM created_pr_claims ORDER BY attempted_at, session_id, pr_url LIMIT 16;

-- name: TouchCreatedPRClaim :execrows
UPDATE created_pr_claims SET attempted_at = ? WHERE session_id = ? AND pr_url = ?;

-- name: FinishCreatedPRClaim :exec
DELETE FROM created_pr_claims WHERE session_id = ? AND pr_url = ?;
