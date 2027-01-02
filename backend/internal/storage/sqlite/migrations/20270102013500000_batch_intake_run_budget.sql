-- +goose Up
-- Internal, offline-only reservation foundation. Opening a window requires
-- explicit owner approval; there is no public writer or automatic scheduler.
-- +goose StatementBegin
CREATE TABLE batch_intake_run_budgets (
    window_id TEXT PRIMARY KEY NOT NULL CHECK (length(window_id) > 0),
    host_id TEXT NOT NULL CHECK (length(host_id) > 0),
    opens_at_ns INTEGER NOT NULL,
    closes_at_ns INTEGER NOT NULL CHECK (closes_at_ns > opens_at_ns),
    max_unique_tasks INTEGER NOT NULL CHECK (max_unique_tasks > 0),
    max_workers INTEGER NOT NULL CHECK (max_workers > 0),
    admission_revision INTEGER NOT NULL DEFAULT 0 CHECK (admission_revision >= 0)
);

CREATE TABLE batch_intake_run_approved_items (
    window_id TEXT NOT NULL REFERENCES batch_intake_run_budgets(window_id),
    item_id TEXT NOT NULL,
    project_id TEXT NOT NULL,
    task_key TEXT NOT NULL CHECK (length(task_key) > 0),
    scope_hash TEXT NOT NULL CHECK (length(scope_hash) = 64),
    PRIMARY KEY (window_id, item_id),
    UNIQUE (window_id, project_id, task_key),
    UNIQUE (window_id, item_id, project_id, task_key)
);

-- Keep a charge after lease release, failed launch, completion and deletion
-- of the intake row. Only the same canonical task/item can retry without a
-- new charge, and the original reservation remains attributable.
CREATE TABLE batch_intake_run_charges (
    window_id TEXT NOT NULL REFERENCES batch_intake_run_budgets(window_id),
    project_id TEXT NOT NULL,
    task_key TEXT NOT NULL,
    item_id TEXT NOT NULL,
    spawn_client_request_id TEXT NOT NULL CHECK (length(spawn_client_request_id) > 0),
    first_attempt_count INTEGER NOT NULL CHECK (first_attempt_count = 1),
    first_claimed_at_ns INTEGER NOT NULL,
    PRIMARY KEY (window_id, project_id, task_key),
    UNIQUE (window_id, item_id),
    UNIQUE (window_id, spawn_client_request_id),
    FOREIGN KEY (window_id, item_id, project_id, task_key)
        REFERENCES batch_intake_run_approved_items(window_id, item_id, project_id, task_key)
);
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE batch_intake_run_charges;
DROP TABLE batch_intake_run_approved_items;
DROP TABLE batch_intake_run_budgets;
-- +goose StatementEnd
