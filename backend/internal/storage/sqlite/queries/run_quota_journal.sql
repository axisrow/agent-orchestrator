-- name: StartJournalRun :execrows
INSERT INTO journal_runs (
    run_id, session_id, task_id, project_id, issue_id, head_sha, role, harness,
    provider, account_id, configured_model, configured_effort, actual_model,
    actual_effort, started_ms
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (run_id) DO NOTHING;

-- name: FinishJournalRun :execrows
UPDATE journal_runs SET finished_ms = ?, result_code = ?, checkpoint_id = ?,
    actual_model = coalesce(?, actual_model), actual_effort = coalesce(?, actual_effort)
WHERE run_id = ? AND finished_ms IS NULL;

-- name: RecordJournalRunTokens :execrows
-- Caller must supply an explicit run/event association, not infer from time.
INSERT INTO journal_run_tokens (
    run_id, session_id, source_event_key, model_id,
    input_tokens, cached_input_tokens, output_tokens
)
SELECT r.run_id, r.session_id, e.source_event_key, e.model_id,
       e.input_tokens, e.cached_input_tokens, e.output_tokens
FROM journal_runs r
JOIN usage_bindings b ON b.session_id = r.session_id AND b.harness = r.harness
JOIN model_usage_events e ON e.binding_id = b.id
WHERE r.run_id = ? AND e.id = ? AND e.usage_measurement_kind = 'native_reported'
ON CONFLICT (session_id, source_event_key) DO NOTHING;

-- name: GetJournalRun :one
SELECT * FROM journal_runs WHERE run_id = ?;

-- name: ListJournalRunTokens :many
-- Empty means unmeasured, not zero. Cached input is a subset of input.
SELECT * FROM journal_run_tokens WHERE run_id = ? ORDER BY source_event_key;

-- name: RecordJournalQuotaSample :execrows
INSERT INTO journal_quota_samples (
    sample_id, provider, account_id, window_id, observed_ms, reset_ms,
    source_kind, freshness, used_bps
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (sample_id) DO NOTHING;

-- name: GetJournalQuotaSample :one
SELECT * FROM journal_quota_samples WHERE sample_id = ?;

-- name: GetJournalQuotaInterval :one
-- Always shared: even a lone worker cannot exclude outside account activity.
-- Basis points of subscription used, never a per-run or token-derived charge.
SELECT a.sample_id AS before_id, b.sample_id AS after_id,
       'shared' AS attribution, 'unknown' AS individual_percentage,
       CASE WHEN a.provider = b.provider AND a.account_id = b.account_id
             AND a.window_id = b.window_id AND a.reset_ms = b.reset_ms
             AND a.observed_ms < b.observed_ms AND b.observed_ms < b.reset_ms
             AND a.freshness = 'fresh' AND b.freshness = 'fresh'
             AND a.source_kind = b.source_kind AND lower(trim(a.source_kind)) <> 'unknown'
             AND b.used_bps >= a.used_bps
            THEN b.used_bps - a.used_bps END AS shared_delta_bps
FROM journal_quota_samples a CROSS JOIN journal_quota_samples b
WHERE a.sample_id = ? AND b.sample_id = ?;

-- name: ListJournalIntervalRuns :many
-- Possible participants only. The interval stays shared even if this is empty.
SELECT r.run_id
FROM journal_quota_samples a
JOIN journal_quota_samples b ON a.provider = b.provider
    AND a.account_id = b.account_id AND a.window_id = b.window_id
JOIN journal_runs r ON r.provider = a.provider AND r.account_id = a.account_id
WHERE a.sample_id = ? AND b.sample_id = ? AND a.observed_ms < b.observed_ms
  AND r.started_ms < b.observed_ms
  AND (r.finished_ms IS NULL OR r.finished_ms > a.observed_ms)
ORDER BY r.run_id;
