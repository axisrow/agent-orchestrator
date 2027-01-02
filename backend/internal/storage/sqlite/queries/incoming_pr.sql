-- name: EnsureIncomingPRReceipt :exec
INSERT INTO incoming_pr_receipt (pr_url, deadline) VALUES (?, ?)
ON CONFLICT (pr_url) DO NOTHING;

-- name: GetIncomingPRReceipt :one
SELECT sqlc.embed(pr), r.deadline, r.invalidated_at, r.report
FROM pr JOIN incoming_pr_receipt r ON r.pr_url = pr.url
WHERE pr.url = COALESCE(
    (SELECT canonical_url FROM pr_url_alias WHERE alias_url = sqlc.arg(url)),
    sqlc.arg(url)
);

-- name: SetIncomingPRReport :exec
UPDATE incoming_pr_receipt SET report = ? WHERE pr_url = ?;
