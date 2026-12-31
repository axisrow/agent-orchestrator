-- +goose Up
-- Dedicated consumer. Never feed an independent review to the worker-claim loop.
CREATE TABLE ao_review_bot_inbox (
    seq bigserial PRIMARY KEY,
    scope text NOT NULL,
    delivery text NOT NULL,
    digest text NOT NULL,
    payload jsonb NOT NULL,
    received_at timestamptz NOT NULL DEFAULT now(),
    acknowledged_at timestamptz,
    UNIQUE (scope,delivery),
    UNIQUE (scope,digest)
);
CREATE INDEX ao_review_bot_pending ON ao_review_bot_inbox(scope,seq) WHERE acknowledged_at IS NULL;
CREATE TABLE ao_review_bot_revoked(scope text PRIMARY KEY);
CREATE TABLE ao_review_bot_attempt (
    scope text NOT NULL,
    revision text NOT NULL,
    run_id text NOT NULL,
    request_hash text NOT NULL,
    attempts integer NOT NULL CHECK(attempts BETWEEN 1 AND 2),
    attempted_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (scope,revision),
    UNIQUE(scope,run_id)
);
-- +goose Down
DROP TABLE ao_review_bot_attempt, ao_review_bot_revoked, ao_review_bot_inbox;
