-- +goose Up
-- +goose StatementBegin
CREATE TABLE scm_webhook_inbox (
    source TEXT NOT NULL CHECK (source = 'github'),
    delivery_id TEXT NOT NULL CHECK (length(delivery_id) = 36),
    repository_id INTEGER NOT NULL CHECK (repository_id > 0),
    event TEXT NOT NULL CHECK (length(event) > 0),
    body_sha256 TEXT NOT NULL CHECK (length(body_sha256) = 64),
    numbers_json TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    ref TEXT NOT NULL,
    state TEXT NOT NULL CHECK (state IN ('pending', 'claimed', 'processed')),
    received_at_ns INTEGER NOT NULL,
    claim_token TEXT,
    lease_expires_at_ns INTEGER,
    processed_at_ns INTEGER,
    PRIMARY KEY (source, delivery_id),
    CHECK (
        (state = 'pending' AND claim_token IS NULL AND lease_expires_at_ns IS NULL AND processed_at_ns IS NULL)
        OR (state = 'claimed' AND claim_token IS NOT NULL AND lease_expires_at_ns IS NOT NULL AND processed_at_ns IS NULL)
        OR (state = 'processed' AND claim_token IS NULL AND lease_expires_at_ns IS NULL AND processed_at_ns IS NOT NULL)
    )
);
CREATE INDEX idx_scm_webhook_inbox_dispatch
    ON scm_webhook_inbox (state, lease_expires_at_ns, received_at_ns, source, delivery_id);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX idx_scm_webhook_inbox_dispatch;
DROP TABLE scm_webhook_inbox;
-- +goose StatementEnd
