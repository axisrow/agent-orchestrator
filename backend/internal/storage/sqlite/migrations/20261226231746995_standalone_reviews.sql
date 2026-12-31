-- +goose Up
-- review_run requires a worker FK. Independent runs must never appear in
-- session recovery, worker delivery sweeps or merge eligibility queries.
CREATE TABLE standalone_reviews (
    id TEXT PRIMARY KEY,
    pr_url TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    base_sha TEXT NOT NULL,
    payload TEXT NOT NULL,
    UNIQUE (pr_url, head_sha, base_sha)
);

-- +goose Down
DROP TABLE standalone_reviews;
