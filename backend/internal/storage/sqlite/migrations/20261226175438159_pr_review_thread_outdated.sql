-- +goose Up
ALTER TABLE pr_review_threads ADD COLUMN outdated INTEGER NOT NULL DEFAULT 0;

-- Keep provider threads intact. Only supersede a comment tied to an older
-- AO publication when the same harness approved the current head.
CREATE VIEW superseded_ao_comments AS
SELECT c.pr_url, c.comment_id
FROM pr_comment c
JOIN pr_review_threads t ON t.pr_url = c.pr_url AND t.thread_id = c.thread_id
JOIN pr p ON p.url = c.pr_url
JOIN review_run prior ON prior.pr_url = p.url AND prior.session_id = p.session_id
    AND prior.github_review_id = c.review_id
JOIN review_run latest ON latest.id = (
    SELECT r.id FROM review_run r
    WHERE r.session_id = p.session_id AND r.pr_url = p.url
      AND r.target_sha = p.head_sha AND r.harness = prior.harness
    ORDER BY r.created_at DESC, r.id DESC LIMIT 1
)
WHERE t.outdated = 1 AND c.review_id != '' AND p.head_sha != ''
  AND prior.target_sha != '' AND prior.target_sha != p.head_sha
  AND latest.created_at > prior.created_at
  AND latest.status IN ('complete', 'delivered') AND latest.verdict = 'approved';

-- +goose Down
DROP VIEW superseded_ao_comments;
ALTER TABLE pr_review_threads DROP COLUMN outdated;
