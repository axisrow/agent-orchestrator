-- Fork issue #407: bounded automatic recovery of uncertain review publications.
-- publish_attempts counts the provider POSTs one review run has consumed (the
-- submit-time publication included). The automatic recovery pass reads it to
-- stop retrying a run whose transport keeps losing publications, and because it
-- is persisted, a daemon restart cannot reset the budget and start the loop
-- over. An operator's explicit `ao review publish` is not budgeted: it
-- reconciles against the provider before posting, so it cannot duplicate a
-- review.
-- +goose Up
ALTER TABLE review_run ADD COLUMN publish_attempts INTEGER NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE review_run DROP COLUMN publish_attempts;
