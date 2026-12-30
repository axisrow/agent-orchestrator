-- +goose Up
-- Append only daemon facts. A head is associated with a worker, not proof
-- that the worker authored any particular commit. Never backfill from PR text.
CREATE TABLE passport_event (
    seq INTEGER PRIMARY KEY,
    session_id TEXT NOT NULL,
    run_id TEXT NOT NULL,
    task_id TEXT NOT NULL,
    harness TEXT NOT NULL,
    requested_model TEXT NOT NULL,
    effort TEXT NOT NULL,
    route_host TEXT NOT NULL,
    route_model TEXT NOT NULL,
    turn_id TEXT NOT NULL
);
CREATE INDEX passport_worker ON passport_event(session_id, seq);
CREATE UNIQUE INDEX passport_turn ON passport_event(session_id, turn_id) WHERE turn_id <> '';

-- Keep only the authority of a simple HTTP(S) route. Never copy credentials,
-- query strings, paths or fragments to the history.
CREATE VIEW passport_capture AS SELECT '' AS worker, '' AS turn;
-- +goose StatementBegin
CREATE TRIGGER passport_snapshot INSTEAD OF INSERT ON passport_capture
BEGIN
    INSERT OR IGNORE INTO passport_event
    SELECT NULL, id, launch, issue_id, harness, model, effort,
        CASE WHEN authority NOT GLOB '*[^a-zA-Z0-9.:-]*' THEN authority ELSE '' END,
        provider_model, NEW.turn
    FROM (SELECT id, launch, issue_id, harness, model, effort, provider_model,
        CASE WHEN provider_base_url LIKE 'https://%' OR provider_base_url LIKE 'http://%'
            THEN substr(rest, 1, instr(rest || '/', '/') - 1) ELSE '' END AS authority
        FROM (SELECT id, issue_id, harness, model, effort, provider_model, provider_base_url,
            CASE WHEN session_mode = 'chat' THEN controller_generation ELSE runtime_launch_id END AS launch,
            substr(provider_base_url, instr(provider_base_url, '://') + 3) AS rest
            FROM sessions WHERE id = NEW.worker))
    WHERE launch <> '';
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER passport_launch AFTER INSERT ON sessions
BEGIN
    INSERT INTO passport_capture VALUES(NEW.id, '');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER passport_switch AFTER UPDATE ON sessions
WHEN NEW.runtime_launch_id IS NOT OLD.runtime_launch_id OR NEW.model IS NOT OLD.model
    OR NEW.controller_generation IS NOT OLD.controller_generation
    OR NEW.effort IS NOT OLD.effort OR NEW.harness IS NOT OLD.harness
    OR NEW.provider_base_url IS NOT OLD.provider_base_url OR NEW.provider_model IS NOT OLD.provider_model
BEGIN
    INSERT INTO passport_capture VALUES(NEW.id, '');
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER passport_turn_started AFTER INSERT ON conversation_turns
WHEN NEW.state = 'running'
AND NEW.handled_by_review_id IS NULL AND NEW.controller_generation <> ''
AND NEW.controller_generation = (SELECT controller_generation FROM sessions WHERE id = NEW.handled_by_session_id AND session_mode = 'chat')
BEGIN
    INSERT INTO passport_capture VALUES(NEW.handled_by_session_id, NEW.id);
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER passport_turn_running AFTER UPDATE OF state ON conversation_turns
WHEN NEW.state = 'running' AND OLD.state = 'queued'
AND NEW.handled_by_review_id IS NULL AND NEW.controller_generation <> ''
AND NEW.controller_generation = (SELECT controller_generation FROM sessions WHERE id = NEW.handled_by_session_id AND session_mode = 'chat')
BEGIN
    INSERT INTO passport_capture VALUES(NEW.handled_by_session_id, NEW.id);
END;
-- +goose StatementEnd

CREATE TABLE passport_head (
    pr_url TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    session_id TEXT NOT NULL,
    through_seq INTEGER NOT NULL,
    PRIMARY KEY (pr_url, head_sha, session_id)
);
CREATE TABLE passport_merge (
    pr_url TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    actor TEXT NOT NULL,
    PRIMARY KEY (pr_url, head_sha)
);
CREATE TABLE passport_review (
    pr_url TEXT NOT NULL,
    review_id TEXT NOT NULL,
    target_sha TEXT NOT NULL,
    author TEXT NOT NULL,
    state TEXT NOT NULL,
    PRIMARY KEY (pr_url, review_id, target_sha, state)
);

-- +goose Down
DROP TABLE passport_review;
DROP TABLE passport_merge;
DROP TABLE passport_head;
DROP TRIGGER passport_turn_running;
DROP TRIGGER passport_turn_started;
DROP TRIGGER passport_switch;
DROP TRIGGER passport_launch;
DROP TRIGGER passport_snapshot;
DROP VIEW passport_capture;
DROP TABLE passport_event;
