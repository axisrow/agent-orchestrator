-- +goose Up
CREATE TABLE created_pr_claims (
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    pr_url TEXT NOT NULL,
    attempted_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (session_id, pr_url)
);
CREATE INDEX created_pr_claims_attempted ON created_pr_claims(attempted_at, session_id, pr_url);

-- +goose Down
DROP TABLE created_pr_claims;
