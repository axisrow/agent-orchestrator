-- +goose Up
-- Visible state of automatic launch retries (#439): one JSON payload naming
-- the attempts made against the retry limit, the last failure, and when the
-- next automatic attempt fires. NULL while no automatic retry is in play.
-- Written only by the launch-retry supervisor's narrow setter, so a stale
-- full-row write cannot revert it.
ALTER TABLE sessions ADD COLUMN provision_attempts TEXT;

-- +goose Down
ALTER TABLE sessions DROP COLUMN provision_attempts;
