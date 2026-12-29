# QA matrix: 150 synthetic tasks on three fake hosts

Fork issue axisrow/agent-orchestrator#688. Independent, test-only QA for the
batch queue line: the #512 task gate, the #555 batch intake and placement.
Nothing here changes storage, migrations, the API or runtime wiring, and no
production code imports this package.

## Where this stands

| What | Commit |
| --- | --- |
| Base this package compiles on | `fork/main` at `791526d7f80addf096a23bc7197d00635cff2494`, the merge of #692 on top of #691 and #690 |
| First checkpoint, kept as is: two Linux hosts and one Mac | `ao/qa-fixtures/688-batch-queue-matrix` at `80b1a8d1405d919d8d49a780ca4feffd86405fd3`, on `65de5ddee939dd913afada6a0a06c78e466189b6` |
| Second checkpoint, kept as is: three OSes, before the prerequisites merged | `ao/qa-fixtures/688-three-os` at `7d7ddfd56cabb18e45287350f02196754c651cf0`, on `500b18500145992b8e5cc7c50cfbe0becfde52e4` |
| Not merged: queue plan, receipt gate, placement, dispatch | `ao/ao512-patch/integration` at `072883cc9cf83e159497e2f7ff24c7f5949ab5ea` |

The tests call only interfaces that are on the base: `domain.StartUnlessHeld`,
the batch intake store, `domain.BatchIntakePlanFacts` and `capacityobs`.
Nothing is copied or stubbed from the unmerged stack, and no missing API is
imitated. Checked with `git grep` on the base: `domain.PlanQueue`,
`MergeReceiptGate`, `placement` and `RunQueueDispatchOnce` are absent.

## Status

- **PASS**: the named test in this package ran green on the base commit.
- **BLOCKED**: the production interface the scenario needs is absent from the
  base. Not executed, not simulated. The row names the interface and the test
  that covers the scenario on the unmerged integration stack.

## Fixture

`synthTasks()` returns 150 tasks and `fakeHosts()` returns three fake hosts,
one for each OS: Linux, macOS and Windows.

Tasks are `T001` to `T150`, one issue each, priority 150 down to 1. Every third
task is a root (50), the next one depends on it (50) and the third on both (50),
so every chain is three tasks and nothing points forward. A chain stays on one
OS and the chains take linux, macos and windows in turn, which gives 51 linux,
51 macos and 48 windows tasks. The harness alternates claude and codex. Every
tenth task is heavy.

| Host | OS | Harnesses | Slots | Reserved | Heavy slots |
| --- | --- | --- | --- | --- | --- |
| `linux-1` | linux | claude, codex | 6 | 1 | 2 |
| `mac-1` | macos | claude, codex | 4 | 1 | 1 |
| `win-1` | windows | claude, codex | 4 | 1 | 1 |

A task fits the host of its own OS and no other: the 48 Windows tasks fit
`win-1` alone, and the other 102 fit no Windows host. A batch can use eleven
slots at once. Hosts, workers and providers are plain data and are never
contacted. OS counts below are always linux, macos, windows.

The store tests submit the fixture as one plan. Each row keeps its harness and
dependencies as plan facts and names the host of its own OS as the only
allowed one.

## PASS: runnable on the base

| ID | Scenario | Expected | Interface | Test |
| --- | --- | --- | --- | --- |
| FX-1 | Fixture shape | 150 tasks and 3 hosts; unique task IDs; every dependency points at an earlier task, so the graph is acyclic; every host keeps at least one usable slot | none, data only | `TestFixtureShape` |
| FX-2 | Linux, macOS and Windows are distinct | One host per OS. Each task fits exactly one host: `linux-1` takes 51 tasks and refuses 99, `mac-1` 51 and 99, `win-1` 48 and 102 | none, data only | `TestHostsAndTasksDistinguishThreeOSes` |
| FX-3 | Fixture is deterministic | The SHA-256 of both lists equals the pinned value | none, data only | `TestFixtureDigestIsPinned` |
| HOLD-1 | No predecessor merged | 50 roots start and 100 are held; every hold names the task's first dependency; started plus held is 150, so no task is lost. By OS: 17, 17, 16 started and 34, 34, 32 held | `domain.StartUnlessHeld` | `TestNothingConfirmedStartsRootsOnlyAndAccountsForEveryTask` |
| HOLD-2 | Every predecessor merged | 150 starts, each task once, no hold. By OS: 51, 51, 48 | `domain.StartUnlessHeld` | `TestAllMergedStartsEveryTaskExactlyOnce` |
| HOLD-3 | Only roots merged, a partial or stale observation | 50 single-dependency tasks start; 50 joins stay held on their unmerged single; once that one merges, they start. The first pass starts 100 tasks and the second 50: 34, 34, 32, then 17, 17, 16 by OS | `domain.StartUnlessHeld` | `TestRootsOnlyMergedHoldsJoinsOnTheirSinglePredecessor` |
| HOLD-4 | The same dependency listed three times | One start per evaluation; the hold still reports the first dependency | `domain.StartUnlessHeld` | `TestRepeatedDependencyStartsOnceAndHoldsOnTheFirstOpenOne` |
| DEDUP-1 | The 150-task plan is submitted three times. The third submission carries other IDs, every host as allowed, another harness and no dependencies | One row per task, in task order. Each replay returns the stored rows with the facts the first submission wrote. The rollup counts 150 pending: 51 tasks name `linux-1`, 51 `mac-1` and 48 `win-1` | `store.EnqueueBatchIntake`, `store.ListBatchIntakeItems`, `store.BatchIntakeRollup` | `TestDuplicateSubmissionsKeepOneRowPerTask` |
| DEP-1 | Dependencies are read back from a reopened store after a replay that dropped them | Every stored dependency equals the plan. The gate on the stored facts starts the same 50 roots and holds 100, each on its first stored dependency. With every dependency confirmed it starts 150 | `store.ListBatchIntakeItems`, `domain.StartUnlessHeld` | `TestStoredDependenciesHoldTheGateAfterReplayAndReopen` |
| RESTART-1 | Five claims, three completions and one failure, then the store is closed and reopened | The rollup is 145 pending, 1 claimed, 3 done, 1 failed. All 150 rows keep their facts, and the claimed row keeps its lease | `store.Close`, `sqlite.OpenPreMigrated` | `TestBatchSurvivesReconnectAndStaleAttemptCannotComplete` |
| FALSE-1 | The reopened row's lease expires and it is claimed again. The attempt from before the reopen reports afterwards | Neither a completion nor a failure from the stale attempt applies, with its own number or with zero. The current attempt completes the row once. Final rollup: 145 pending, 4 done, 1 failed | `store.ClaimNextBatchIntakeItem`, `store.CompleteBatchIntakeItem`, `store.FailBatchIntakeItem` | `TestBatchSurvivesReconnectAndStaleAttemptCannotComplete` |
| OBS-1 | Each fake host is read fresh, two minutes late, from the future, not at all, at its slot cap and again below it | A fresh reading classifies CPU, memory and sessions, yet the host reports unknown while disk and IO have no producer. A stale or future reading keeps its values but claims no state. An unread host has no values. A host at its cap is saturated, and the next lower reading recovers | `capacityobs.Host` | `TestStaleReadingHoldsOnlyItsOwnHost` |
| MVP-1 | Fork issue #689 S4 MVP, one local fake host: submit a 6-task plan, gate it, claim, start on the synthetic adapter, settle, restart, reconcile | The gate holds the four dependents before any completion. After a reopen the duplicate submission adds no row, fact or launch; the live lease is not handed out twice; the expired pre-start lease is retried as attempt 2 and its stale attempts settle nothing. Each resumed claim settles exactly once and the rest drains in stored order. Final rollup 6 done, one launch and one final state per task, M2 carries attempt 2 | store intake, `domain.StartUnlessHeld` | `TestLocalHostLifecycleResumesWithoutDuplicateOwnership` |

Already executed on the base by the merged store tests and not repeated here:
a live lease is not handed out twice and an expired lease returns to pending
(`TestBatchIntakeClaimsAreIndependentWhileLeaseLive`,
`TestBatchIntakeLeaseExpiryReleasesWithoutDuplicateDispatch`).

`domain.StartUnlessHeld` has no production caller on the base, so HOLD-1 to
HOLD-4 and DEP-1 check the gate itself, not a queue. MVP-1 adds a test-local
drain loop over the store and the gate on one fake host; a production queue,
receipt gate or dispatch still does not exist and is not wired.

## BLOCKED until S4: absent from the base

| ID | Scenario | Expected | Missing interface | Covered on the integration stack by |
| --- | --- | --- | --- | --- |
| DEDUP-3 | The plan is evaluated again after a start | No second start of the same task. The gate is a pure function, so every evaluation that finds all dependencies confirmed calls start again | `domain.PlanQueue` and an admission that knows the task | `TestAO512OwnerPrecedesDuplicate`, `TestIntegrationContractQueuePreventsSecondSpawnOnTask` |
| FALSE-2 | Green CI or an idle worker is offered as proof | Not a completion; only an exact merged receipt counts. On the base whatever the caller's `confirmed` returns releases the task | `domain.NewMergeReceiptGate`, `MergeReceiptGate.Confirmed` | `TestAO512DependencyUnknownAndConfirmed`, `TestIntegrationContractRejectsNonExactFacts` |
| FALSE-3 | The launch outcome is unknown when a lease expires | Kept unknown across a restart: not counted done and not retried until a no-effect confirmation. On the base the row is handed out again as a new attempt, which `TestBatchSurvivesReconnectAndStaleAttemptCannotComplete` relies on | `placement.Dispatcher.ConfirmNoEffect`, `ClaimRetry`, `store.ReleaseBatchIntakeItemLease` | `TestPlacementSQLiteExpiredLeaseIsNotReassigned`, `TestIntegrationDispatcherUnknownRecoveryBetweenRuns` |
| BLOCK-1 | A Windows task is offered to `linux-1` or `mac-1`, or a host lacks the task's harness | An explicit blocked reason; never a launch on an incompatible host and never a silent drop. On the base only the store touches `AllowedHosts` and `Needs` | `domain.QueueTask.CompatibleRoute`, `placement.compatible` | `TestAO512150TwoRouteProjection` |
| BLOCK-2 | A task is unapproved, has no criterion or depends on an unknown task | Blocked with a reason; duplicate or empty IDs are an error | `domain.PlanQueue` | `TestAO512TwentyTasks`, `TestAO512InvalidInput`, `TestAO512UnknownStateAndMissingKey` |
| STALE-1 | A host readiness sample is older than the run | The host is held and the launch is refused. The observation half is PASS in OBS-1; nothing on the base calls `capacityobs.Host` | `placement.Policy.inspect`, `placement.Host.Sample` | `TestIntegrationDispatcherStaleSampleFailsClosed` |
| STALE-2 | A receipt names an older revision or base | It does not release the dependent | `domain.MergeExpectation.Revision`, `domain.MergeReceipt.Revision` | `TestIntegrationContractBaseAdvanceBlocksStaleRound` |
| RESTART-2 | The daemon restarts with a batch half processed | The rest of the batch completes, each task once. The store half is PASS in RESTART-1 | `daemon.RunQueueDispatchOnce` | `TestIntegrationPlacementTwoHosts150Durable`, `TestUnknownStartRestart` |
| CAP-1 | More tasks are ready than there are slots | Per host, live claims never exceed slots minus reserved, and heavy claims never exceed heavy slots. On the base `ClaimNextBatchIntakeItem` takes no capacity and returns the next eligible row | `placement.Policy.Plan` | `TestPlacementContract150` |
| CAP-2 | An account budget is exhausted | Its tasks wait with an `account_limit` reason while other accounts keep flowing | `placement.Quotas`, `placement.Budget` | `TestScopeAndBudgets` |
| CAP-3 | The plan gets fewer slots than there are ready tasks | At most that many are selected and the rest are a shortfall | the `slots` parameter of `domain.PlanQueue` | `TestAO512CapacityAndReserveBoundaries` |
| HOST-1 | A Windows task is ready and `win-1` is full | It waits with a reason and is never started on `linux-1` or `mac-1` | `placement.compatible`, `placement.Policy.Plan` | none; existing contracts use two hosts |
| HOST-2 | `win-1` is unhealthy or under pressure | Its 48 tasks wait with a reason while `linux-1` and `mac-1` keep draining | `placement.Policy.inspect` | `TestPressureRecovery`, on two hosts |
| HOST-3 | 150 tasks go through eleven usable slots on three hosts | Per-host totals are 51, 51 and 48, and each task is placed once | `placement.Policy.Plan`, `daemon.RunQueueDispatchOnce` | none; existing contracts expect a 60/90 split on two hosts |
| ISO-1 | The whole batch is dispatched with a synthetic harness | No worker, provider, network or daemon call | the injected harness of `session.Service.Spawn`, `daemon.RunQueueDispatchOnce` | `TestIntegrationOrchestrationEntrypointDispatch` |

## What is not implemented until S4

Checked on the base with `git grep`, outside tests and generated code.

- Nothing decides a launch from the stored facts. `AllowedHosts` and `Needs`
  are written and returned by `batch_intake_store.go` and read by nothing else,
  so a capability mismatch and an unauthorized fallback are recorded, not
  refused.
- There is no queue plan and no receipt gate, so a second start of the same
  task and a false completion are not prevented.
- An unknown launch outcome is retried. `ClaimNextBatchIntakeItem` hands an
  expired row out again as a new attempt and
  `ReleaseExpiredBatchIntakeItemLeases` returns it to pending. Whether that is
  accepted, or the row must wait for a no-effect confirmation as on the
  integration stack, is an open decision.
- No slot, heavy-slot or account cap applies to a claim.
- `capacityobs.Host` and `capacityobs.Quota` have no caller on the base. A
  stale or saturated host changes nothing until something holds launches
  because of it.
- Only the store reopen is tested. No loop resumes a batch after a daemon
  restart, and there is no synthetic end-to-end dispatch.
- Quota observations are left to the merged `TestQuota`. This package adds no
  case for them.

## Run and isolation

```sh
cd backend
GOPROXY=off go test -p 1 ./internal/qaqueue/ -count=1
GOPROXY=off go vet ./internal/qaqueue/
```

Both ran offline on the base commit with the caches already on the machine.
The store tests open a real store in a temporary directory and start no
daemon. On the first checkpoint the fixture-only binary was also checked with
`go list -deps` and under a `sandbox-exec` profile that denies all network
access. Neither check was repeated after that.
