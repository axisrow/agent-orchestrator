-- name: MarkPRMerged :execrows
UPDATE pr
SET pr_state = 'merged',
    is_draft = FALSE,
    is_merged = TRUE,
    is_closed = FALSE,
    head_sha = sqlc.arg(head_sha),
    merged_at_provider = COALESCE(sqlc.narg(merged_at_provider), merged_at_provider),
    merge_commit_sha = sqlc.arg(merge_commit_sha),
    state_changed_at = sqlc.arg(state_changed_at),
    updated_at = sqlc.arg(updated_at),
    observed_at = sqlc.arg(observed_at)
WHERE url = sqlc.arg(url);
