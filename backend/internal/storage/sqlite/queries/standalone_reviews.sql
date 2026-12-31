-- name: SaveStandaloneReview :exec
INSERT INTO standalone_reviews (id, pr_url, head_sha, base_sha, payload)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT (id) DO UPDATE SET payload = excluded.payload;

-- name: ListStandaloneReviews :many
SELECT payload FROM standalone_reviews ORDER BY rowid DESC;
