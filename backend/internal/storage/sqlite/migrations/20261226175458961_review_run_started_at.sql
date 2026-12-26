-- +goose Up
ALTER TABLE review_run ADD COLUMN started_at TIMESTAMP;
-- Null on pre-upgrade rows whose reviewers never received a pickup command.
ALTER TABLE review_run ADD COLUMN pickup_wait_since TIMESTAMP;

-- One reviewer can receive multiple batches. Give all waiting heads a
-- full pickup window after confirmed work finishes, preserving legacy NULLs.
-- +goose StatementBegin
CREATE TRIGGER review_run_advance_queue
AFTER UPDATE OF status ON review_run
WHEN OLD.status = 'running' AND NEW.status != 'running' AND OLD.started_at IS NOT NULL
BEGIN
    UPDATE review_run SET pickup_wait_since = CURRENT_TIMESTAMP
    WHERE review_id = OLD.review_id AND status = 'running' AND started_at IS NULL AND pickup_wait_since IS NOT NULL;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER review_run_pickup_cdc
AFTER UPDATE OF started_at ON review_run
WHEN OLD.started_at IS NULL AND NEW.started_at IS NOT NULL
BEGIN
    UPDATE review SET reviewer_activity_state = 'active', updated_at = NEW.started_at WHERE id = NEW.review_id;
    INSERT INTO change_log (project_id, session_id, event_type, payload, created_at)
    VALUES ((SELECT project_id FROM sessions WHERE id = NEW.session_id), NEW.session_id,
        'review_run_updated', json_object('id', NEW.id, 'sessionId', NEW.session_id,
            'reviewId', NEW.review_id, 'pr', NEW.pr_url, 'targetSha', NEW.target_sha,
            'status', NEW.status, 'startedAt', NEW.started_at), NEW.started_at);
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER review_run_pickup_cdc;
DROP TRIGGER review_run_advance_queue;
ALTER TABLE review_run DROP COLUMN pickup_wait_since;
ALTER TABLE review_run DROP COLUMN started_at;
