-- +goose Up
-- Scoped command cursors, queue policy and scheduling metadata only. Review
-- results continue to use independent standalone_reviews, never worker FKs.
CREATE TABLE review_bot_state (
    scope TEXT PRIMARY KEY,
    payload TEXT NOT NULL CHECK(json_valid(payload))
);
-- +goose Down
DROP TABLE review_bot_state;
