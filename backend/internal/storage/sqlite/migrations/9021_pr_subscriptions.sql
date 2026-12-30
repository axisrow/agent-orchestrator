-- Background CI (opt-in) and PR event subscriptions (fork issue #751).
--
-- background_ci gates new watches: the daemon refuses to create one while the
-- switch is off, so a machine that never opted in keeps today's behavior.
-- pr_subscriptions holds a session's one-shot watch on one pull request at one
-- exact head commit: the first subscribed CI event the PR reaches is delivered
-- to the session once, and the watch closes. It never concludes about a head
-- it was not watching.
-- +goose Up
ALTER TABLE app_settings ADD COLUMN background_ci INTEGER NOT NULL DEFAULT 0
    CHECK (background_ci IN (0, 1));

CREATE TABLE pr_subscriptions (
    id TEXT PRIMARY KEY,
    session_id TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    pr_url TEXT NOT NULL,
    pr_number INTEGER NOT NULL DEFAULT 0,
    events_json TEXT NOT NULL,
    note TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    baseline_json TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'fired', 'canceled')),
    fired_event TEXT NOT NULL DEFAULT '',
    fired_summary TEXT NOT NULL DEFAULT '',
    created_at TIMESTAMP NOT NULL,
    closed_at TIMESTAMP,
    CHECK ((status = 'active') = (closed_at IS NULL))
);

CREATE INDEX idx_pr_subscriptions_session_status ON pr_subscriptions(session_id, status);
CREATE INDEX idx_pr_subscriptions_pr_status ON pr_subscriptions(pr_url, status);

-- +goose Down
ALTER TABLE app_settings DROP COLUMN background_ci;
DROP TABLE IF EXISTS pr_subscriptions;
