-- name: LoadReviewBotState :one
SELECT payload FROM review_bot_state WHERE scope=?;

-- name: SaveReviewBotState :exec
INSERT INTO review_bot_state(scope,payload) VALUES(?,?)
ON CONFLICT(scope) DO UPDATE SET payload=excluded.payload;
