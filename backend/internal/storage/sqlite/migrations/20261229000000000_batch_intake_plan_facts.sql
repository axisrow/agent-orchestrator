-- +goose Up
-- Fork #686: approved plan facts of one submitted batch item. Rows that
-- predate this migration stay without facts and are never backfilled.
-- +goose StatementBegin
CREATE TABLE batch_intake_plan_facts (
    item_id         TEXT PRIMARY KEY REFERENCES batch_intake_items (id) ON DELETE CASCADE,
    repository      TEXT NOT NULL,
    revision        TEXT NOT NULL,
    harness         TEXT NOT NULL,
    provider        TEXT NOT NULL,
    account         TEXT NOT NULL,
    allowed_hosts   TEXT NOT NULL, -- JSON array of strings
    needs           TEXT NOT NULL, -- JSON array of task dependencies
    spawn_issue     TEXT NOT NULL,
    worktree        TEXT NOT NULL,
    heavy           INTEGER NOT NULL DEFAULT 0,
    unknown_outcome INTEGER NOT NULL DEFAULT 0
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE batch_intake_plan_facts;
-- +goose StatementEnd
