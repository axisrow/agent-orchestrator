# Worktree cleanup eligibility study (#602)

Run from the root with Node 24. The test only needs its own file.

```sh
file=test/fixtures/cleanup-eligibility/cleanup.test.mjs
node --permission --allow-fs-read="$PWD/$file" "$file"
```

This is a dry-run model for one assigned worker. It has no daemon, Git,
network, process-control or deletion adapter. It tests a proposed contract
against in-memory data. It does not execute the Go guards or establish that
a real workspace can be removed.

## Evidence and gaps on main at 08ee047d

| Existing source under backend/internal | Reuse and limit |
| --- | --- |
| service/session/workspace_files.go, ReadArchiveWorkspace | Checks registered origin, canonical PR and branch/HEAD, consults stored PRs and rejects unverifiable indexes. Also require a fresh authorized provider read. Porcelain status can miss ignored outputs. |
| domain/archive_guard.go, DecideArchive and RecheckArchive | Reuse the exact merged head, merge after last prompt, complete PR set, 30-second freshness and two-read comparison. Already terminated sessions fail this archive policy. Evaluate cleanup separately. |
| cli/task.go, taskResultFromReport | Persisted report ID, output index and referenceSHA256 identify a reported artifact. Acknowledgment proves message delivery at most. Verify bytes independently. |
| domain/cleanup.go, SessionCleanupRecord | Join generation, runtime release, attempts and disposition. Pending, failed or partial work needs reconciliation. |
| observe/reaper/reaper.go and session_manager/workspace_cleanup.go | Reaper supplies liveness observations. A failed probe leaves uncertainty. Keep pre-remove scripts and replacement teardown outside the read path. |

## Synthetic sample

Each row is a separate scenario for project p, task t, saved session s,
run r, generation 3, workspace w, branch worker, HEAD a × 40. Two observations
at seconds 990 and 999 are compared at 1000. The assignment requires Git
and two artifact outputs (indexes 1 and 3). The table names the changed
fact from an otherwise complete pair. No historical sessions were supplied.

| Scenario | Deciding evidence | Dry run |
| --- | --- | --- |
| unstaged | one modified file | blocked:dirty |
| staged | one index change | blocked:dirty |
| untracked | one new file | blocked:dirty |
| ignored | one unclassified file (#677) | unknown:inventory |
| unpublished | one unique local commit | blocked:unpublished |
| report only | report available, no remote proof | unknown:git |
| tracking ref | cached remote only | unknown:git |
| pending | report pending | blocked:report |
| missing receipt | only one artifact verified | unknown:manifest |
| confirmed | live merged head and both accepted byte digests | proposed |

Ten scenarios yield five blocked (three dirty, one unpublished, one pending),
four unknown and one confirmed proposal. Additional race and replay tests
are excluded from the sample. No cause of a missing PR can be inferred.
A real study would join saved session and transcript IDs with last prompt,
operation, report and archive timestamps. Record only counts and reason codes.
Keep missing evidence unknown and avoid copying prompts, paths or file bodies.

## Minimum design

1. Bind an immutable expected-output manifest to the assignment before work.
   Register project/task/session/run/generation plus canonical workspace identity
   and owned process/resource handles. Require retained session records outside
   the workspace, released runtime, exclusive ownership and zero pending writers.
   Unknown ownership or shared resources require operator reconciliation.
2. Collect one complete snapshot per read, including ignored and nested data.
   Check the authorized remote directly. A tracking ref or closed PR cannot
   establish delivery. A squash with verified original merged PR head can
   match. Otherwise require independent equivalence for all local changes
   before discounting unique commits. This fixture declines that fallback.
3. For each artifact, bind the report and output reference to the same run,
   retrieve the approved durable copy and compare its content digest against
   independent expectations. Store only receipt metadata. Report-only tasks
   need a separately declared contract and durable report acceptance. Neither
   that contract nor trusted storage integration is implemented here.
4. Re-read all facts and replace the previous verdict under the same identity.
   The fixture assumes each timestamp covers all sources. A future collector
   must bound each source's age and invalidate the snapshot on any failure.
   Send blocked rows to the task owner to preserve or deliver work. Route
   unknown rows to the observer for fresh evidence. Show proposed rows for
   review only. Never infer permission from age, archive or a past proposal.
5. On restart discard old authorization. Reconcile lost responses and partial
   attempts against the generation and actual resources before any retry.
   A future executor would need an exclusive writer fence, durable per-step
   journal and conditional generation checks through completion. Two reads
   alone cannot prevent a write after the second read. The replay test checks
   deduplication of displayed decisions only.

Historical sampling, upstream comparisons and any execution policy remain
separate work. This study makes no change to archive, retention or teardown.
