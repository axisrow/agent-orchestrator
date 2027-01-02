-- +goose Up
-- Internal intent journal only. No scheduler or provider authority.
-- A pending intent never expires into permission to repeat a mutation.
-- +goose StatementBegin
CREATE TABLE pr_merge_intents (
    intent_id TEXT PRIMARY KEY NOT NULL CHECK (length(intent_id) > 0),
    provider TEXT NOT NULL CHECK (length(provider) > 0),
    host TEXT NOT NULL CHECK (length(host) > 0),
    repository_id TEXT NOT NULL CHECK (length(repository_id) > 0),
    target_branch TEXT NOT NULL CHECK (length(target_branch) > 0),
    pr_provider_id TEXT NOT NULL CHECK (length(pr_provider_id) > 0),
    pr_number INTEGER NOT NULL CHECK (pr_number > 0),
    expected_head TEXT NOT NULL CHECK (length(expected_head) IN (40, 64)),
    expected_base TEXT NOT NULL CHECK (length(expected_base) = length(expected_head)),
    evidence_digest TEXT NOT NULL CHECK (length(evidence_digest) = 64),
    observed_at_ns INTEGER NOT NULL,
    reserved_at_ns INTEGER NOT NULL CHECK (reserved_at_ns >= observed_at_ns),
    state TEXT NOT NULL DEFAULT 'pending' CHECK (state IN ('pending', 'merged_same_head', 'merged_other_head', 'closed_unmerged')),
    settled_head TEXT NOT NULL DEFAULT '',
    settled_base TEXT NOT NULL DEFAULT '',
    merge_commit TEXT NOT NULL DEFAULT '',
    settled_observed_at_ns INTEGER,
    settled_at_ns INTEGER,
    CHECK (
        (state = 'pending' AND settled_head = '' AND settled_base = '' AND merge_commit = '' AND settled_observed_at_ns IS NULL AND settled_at_ns IS NULL)
        OR
        (state <> 'pending' AND settled_observed_at_ns IS NOT NULL AND settled_at_ns IS NOT NULL
            AND settled_observed_at_ns >= reserved_at_ns AND settled_at_ns >= settled_observed_at_ns
            AND length(settled_head) = length(expected_head) AND length(settled_base) = length(expected_base)
            AND ((state IN ('merged_same_head', 'merged_other_head') AND length(merge_commit) = length(expected_head))
                OR (state = 'closed_unmerged' AND merge_commit = ''))
            AND (state <> 'merged_same_head' OR settled_head = expected_head)
            AND (state <> 'merged_other_head' OR settled_head <> expected_head))
    )
);
CREATE UNIQUE INDEX pr_merge_intents_pending_scope
ON pr_merge_intents(provider, host, repository_id, target_branch) WHERE state = 'pending';
-- Current PR facts do not bind stable repository IDs. Until an actual
-- provider observer can prove that binding, conservatively serialize the
-- whole provider/host. The future canonical scope constraints stay intact.
CREATE UNIQUE INDEX pr_merge_intents_pending_provider_host
ON pr_merge_intents(provider, host) WHERE state = 'pending';
-- Retargeting a PR must not create another unresolved intent for that PR.
CREATE UNIQUE INDEX pr_merge_intents_pending_pr
ON pr_merge_intents(provider, host, pr_provider_id) WHERE state = 'pending';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP TABLE pr_merge_intents;
-- +goose StatementEnd
