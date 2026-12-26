-- +goose Up
-- Preserve the ledger's V1 state CHECK and legacy read semantics.
ALTER TABLE deliveries ADD COLUMN worker_claim TEXT NOT NULL DEFAULT ''
    CHECK (worker_claim = '' OR (kind = 'report' AND (
        (worker_claim = 'blocked' AND state = 'needs_input') OR
        (worker_claim = 'waiting' AND state = 'checkpoint'))));
ALTER TABLE deliveries ADD COLUMN wait_condition TEXT NOT NULL DEFAULT ''
    CHECK ((worker_claim = 'waiting') = (wait_condition <> ''));
ALTER TABLE deliveries ADD COLUMN wait_until TIMESTAMP
    CHECK ((worker_claim = 'waiting') = (wait_until IS NOT NULL));

-- +goose Down
ALTER TABLE deliveries DROP COLUMN wait_until;
ALTER TABLE deliveries DROP COLUMN wait_condition;
ALTER TABLE deliveries DROP COLUMN worker_claim;
