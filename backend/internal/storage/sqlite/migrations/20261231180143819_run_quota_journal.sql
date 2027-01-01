-- +goose Up
-- Immutable launch identity, not current session settings. All times Unix ms.
-- IDs only: never copy report text, prompts, account labels or provider payloads.
CREATE TABLE journal_runs (
    run_id TEXT PRIMARY KEY NOT NULL CHECK (trim(run_id) <> ''),
    session_id TEXT NOT NULL CHECK (trim(session_id) <> ''),
    task_id TEXT,
    project_id TEXT,
    issue_id TEXT,
    head_sha TEXT,
    role TEXT NOT NULL,
    harness TEXT NOT NULL,
    provider TEXT,
    account_id TEXT,
    configured_model TEXT,
    configured_effort TEXT,
    actual_model TEXT,
    actual_effort TEXT,
    started_ms INTEGER NOT NULL,
    finished_ms INTEGER CHECK (finished_ms >= started_ms),
    result_code TEXT,
    checkpoint_id TEXT,
    UNIQUE (run_id, session_id)
) STRICT;

-- Preserve measured receipts even after native usage sources are retired.
CREATE TABLE journal_run_tokens (
    run_id TEXT NOT NULL,
    session_id TEXT NOT NULL,
    source_event_key TEXT NOT NULL,
    model_id TEXT NOT NULL,
    input_tokens INTEGER,
    cached_input_tokens INTEGER,
    output_tokens INTEGER,
    PRIMARY KEY (session_id, source_event_key),
    FOREIGN KEY (run_id, session_id) REFERENCES journal_runs(run_id, session_id)
) STRICT;
CREATE INDEX journal_run_tokens_run ON journal_run_tokens(run_id);

-- Null means unknown; account_id is an opaque local ID, never a credential.
CREATE TABLE journal_quota_samples (
    sample_id TEXT PRIMARY KEY NOT NULL CHECK (trim(sample_id) <> ''),
    provider TEXT CHECK (lower(trim(provider)) NOT IN ('', 'unknown')),
    account_id TEXT CHECK (lower(trim(account_id)) NOT IN ('', 'unknown')),
    window_id TEXT CHECK (lower(trim(window_id)) NOT IN ('', 'unknown')),
    observed_ms INTEGER NOT NULL,
    reset_ms INTEGER,
    source_kind TEXT NOT NULL CHECK (trim(source_kind) <> ''),
    freshness TEXT NOT NULL CHECK (freshness IN ('fresh', 'stale', 'unknown')),
    used_bps INTEGER CHECK (used_bps BETWEEN 0 AND 10000)
) STRICT;

-- +goose Down
DROP TABLE journal_quota_samples;
DROP TABLE journal_run_tokens;
DROP TABLE journal_runs;
