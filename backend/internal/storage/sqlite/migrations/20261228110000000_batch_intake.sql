-- +goose Up
-- +goose StatementBegin
CREATE TABLE batch_intake_items (
    id                      TEXT PRIMARY KEY,
    batch_id                TEXT NOT NULL,
    project_id              TEXT NOT NULL REFERENCES projects (id) ON DELETE CASCADE,
    spawn_client_request_id TEXT NOT NULL,
    prompt                  TEXT NOT NULL CHECK (length(prompt) >= 1),
    session_id              TEXT REFERENCES sessions (id) ON DELETE SET NULL,
    status                  TEXT NOT NULL CHECK (status IN ('pending', 'claimed', 'done', 'failed')),
    attempt_count           INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    claimed_at              TIMESTAMP,
    lease_expires_at        TIMESTAMP,
    finished_at             TIMESTAMP,
    error_message           TEXT,
    created_at              TIMESTAMP NOT NULL,
    updated_at              TIMESTAMP NOT NULL
);

CREATE UNIQUE INDEX idx_batch_intake_items_client_request
    ON batch_intake_items (spawn_client_request_id);
CREATE INDEX idx_batch_intake_items_dispatch
    ON batch_intake_items (status, lease_expires_at, created_at, id);
CREATE INDEX idx_batch_intake_items_batch
    ON batch_intake_items (batch_id, created_at, id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX idx_batch_intake_items_batch;
DROP INDEX idx_batch_intake_items_dispatch;
DROP INDEX idx_batch_intake_items_client_request;
DROP TABLE batch_intake_items;
-- +goose StatementEnd
