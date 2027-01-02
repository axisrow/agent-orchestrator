-- +goose Up
-- One receipt per canonical observed PR. Do not enqueue work on refresh.
CREATE TABLE incoming_pr_receipt (
    pr_url TEXT PRIMARY KEY REFERENCES pr(url) ON DELETE CASCADE,
    deadline DATETIME NOT NULL,
    invalidated_at DATETIME,
    report TEXT NOT NULL DEFAULT ''
);

-- A return to a previously seen SHA or open state must not revive its decision.
-- +goose StatementBegin
CREATE TRIGGER incoming_pr_invalidate AFTER UPDATE OF head_sha, pr_state ON pr
WHEN OLD.head_sha IS NOT NEW.head_sha OR OLD.pr_state IS NOT NEW.pr_state
BEGIN
    UPDATE incoming_pr_receipt
    SET report = '', invalidated_at = COALESCE(NEW.observed_at, NEW.updated_at)
    WHERE pr_url = NEW.url;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER incoming_pr_invalidate;
DROP TABLE incoming_pr_receipt;
