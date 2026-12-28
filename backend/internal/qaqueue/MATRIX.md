# QA matrix: 150 synthetic tasks on three fake hosts

Fork issue axisrow/agent-orchestrator#688. Independent, test-only QA for the
batch queue line: the #512 task gate, the #555 batch intake and placement.
Nothing here changes storage, migrations, the API or runtime wiring, and no
production code imports this package.

## Where this stands

| What | Commit |
| --- | --- |
| Base this package compiles on | `fork/main` at `500b18500145992b8e5cc7c50cfbe0becfde52e4` |
| First checkpoint, kept as is: two Linux hosts and one Mac | `ao/qa-fixtures/688-batch-queue-matrix` at `80b1a8d1405d919d8d49a780ca4feffd86405fd3`, on `65de5ddee939dd913afada6a0a06c78e466189b6` |
| #555 checkpoint, not merged: intake contract | `58bb49be06907c2192cd4510aecc2645244dc30a` |
| S1 (#686), not merged: plan facts on top of the #555 checkpoint | `ao/storage-migration/686-placement-facts` at `54a6a5bca99fe358b685158db9b755ff0099fbb2` |
| S2 (#687), not merged: read-only host and quota observations | `ao/quota-normalize/687-observations` at `2ec5302e71f8d82743e00897ae797c2c03bd435d` |
| Integration stack, not merged: queue plan, receipt gate, placement, dispatch | `ao/ao512-patch/integration` at `072883cc9cf83e159497e2f7ff24c7f5949ab5ea` |

The matrix is built on the base alone and stays separate from S1 and S2. No
code from any unmerged branch is copied or stubbed here. Checked with `git grep`
on their heads: neither S1 nor S2 adds an interface this matrix needs, so every
BLOCKED row stays BLOCKED after both merge. Only the integration stack adds them.

## Status

- **PASS**: the named test in this package ran green on the base commit.
- **BLOCKED**: the production interface the scenario needs is absent from the
  base. Not executed, not simulated. The row names the interface, the branch
  that adds it and the test that already covers it there.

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

## PASS: runnable on the base

The only queue interface on the base is `domain.StartUnlessHeld`, merged with
#520. It has no production caller there, so these scenarios check the gate
itself, not a queue.

| ID | Scenario | Expected | Test |
| --- | --- | --- | --- |
| FX-1 | Fixture shape | 150 tasks and 3 hosts; unique task IDs; every dependency points at an earlier task, so the graph is acyclic; every host keeps at least one usable slot | `TestFixtureShape` |
| FX-2 | Linux, macOS and Windows are distinct | One host per OS. Each task fits exactly one host: `linux-1` takes 51 tasks and refuses 99, `mac-1` 51 and 99, `win-1` 48 and 102 | `TestHostsAndTasksDistinguishThreeOSes` |
| FX-3 | Fixture is deterministic | The SHA-256 of both lists equals the pinned value | `TestFixtureDigestIsPinned` |
| HOLD-1 | No predecessor merged | 50 roots start and 100 are held; every hold names the task's first dependency; started plus held is 150, so no task is lost. By OS: 17, 17, 16 started and 34, 34, 32 held | `TestNothingConfirmedStartsRootsOnlyAndAccountsForEveryTask` |
| HOLD-2 | Every predecessor merged | 150 starts, each task once, no hold. By OS: 51, 51, 48 | `TestAllMergedStartsEveryTaskExactlyOnce` |
| HOLD-3 | Only roots merged, a partial or stale observation | 50 single-dependency tasks start; 50 joins stay held on their unmerged single; once that one merges, they start. The first pass starts 100 tasks and the second 50: 34, 34, 32, then 17, 17, 16 by OS | `TestRootsOnlyMergedHoldsJoinsOnTheirSinglePredecessor` |
| HOLD-4 | The same dependency listed three times | One start per evaluation; the hold still reports the first dependency | `TestRepeatedDependencyStartsOnceAndHoldsOnTheFirstOpenOne` |

## BLOCKED: absent from the base

| ID | Scenario | Expected | Missing interface | Added in | Covered there by |
| --- | --- | --- | --- | --- | --- |
| DEDUP-1 | The same batch is submitted twice | One row and one lease per client request | `store.EnqueueBatchIntake`, `store.GetBatchIntakeItemByClientRequest` | #555 checkpoint | `TestBatchIntakeEnqueueIsIdempotentByClientRequest` |
| DEDUP-2 | Two claims while a lease is live | Never the same item twice | `store.ClaimNextBatchIntakeItem` | #555 checkpoint | `TestBatchIntakeClaimsAreIndependentWhileLeaseLive` |
| DEDUP-3 | The plan is evaluated again after a start | No second start of the same task. The gate is a pure function, so every evaluation that finds all dependencies confirmed calls start again | `domain.PlanQueue` and the spawn admission for an issue-only worker. On the base, admission refuses only a duplicate PR worker (#613) | integration stack | `TestAO512OwnerPrecedesDuplicate`, `TestIntegrationContractQueuePreventsSecondSpawnOnTask` |
| LOSS-1 | 150 items are enqueued and processed | Every item ends in exactly one result; repeating the batch changes nothing | `store.CompleteBatchIntakeItem`, `store.FailBatchIntakeItem`, `store.BatchIntakeRollup` | #555 checkpoint | `TestBatchIntakeDeterministicPerItemResults` |
| LOSS-2 | The store is closed and reopened with items pending or claimed | Nothing is lost and nothing is duplicated | the same store methods | #555 checkpoint | `TestBatchIntakeSurvivesStoreReopen` |
| FALSE-1 | A late result arrives for an attempt whose lease expired | It does not complete the row the next attempt now owns | the `attempt` parameter of `store.CompleteBatchIntakeItem` and `store.FailBatchIntakeItem` | integration stack | `TestPlacementSQLiteStaleClaimCannotComplete` |
| FALSE-2 | Green CI or an idle worker is offered as proof | Not a completion; only an exact merged receipt counts | `domain.NewMergeReceiptGate`, `MergeReceiptGate.Confirmed` | integration stack | `TestAO512DependencyUnknownAndConfirmed`, `TestIntegrationContractRejectsNonExactFacts` |
| FALSE-3 | The launch outcome is unknown when a lease expires | Kept unknown across a restart: not counted done and not retried until a no-effect confirmation | `placement.Dispatcher.ConfirmNoEffect`, `ClaimRetry`, `placement.LeaseStore`, `store.ReleaseBatchIntakeItemLease` | integration stack | `TestPlacementSQLiteExpiredLeaseIsNotReassigned`, `TestIntegrationDispatcherUnknownRecoveryBetweenRuns` |
| BLOCK-1 | A Windows task is offered to `linux-1` or `mac-1`, or a host lacks the task's harness | An explicit blocked reason; never a launch on an incompatible host and never a silent drop | `domain.QueueTask.CompatibleRoute`, `placement.compatible` | integration stack | `TestAO512150TwoRouteProjection` |
| BLOCK-2 | A task is unapproved, has no criterion or depends on an unknown task | Blocked with a reason; duplicate or empty IDs are an error | `domain.PlanQueue` | integration stack | `TestAO512TwentyTasks`, `TestAO512InvalidInput`, `TestAO512UnknownStateAndMissingKey` |
| STALE-1 | A host readiness sample is older than the run | The host is held and the launch is refused | `placement.Policy.inspect`, `placement.Host.Sample` | integration stack | `TestIntegrationDispatcherStaleSampleFailsClosed` |
| STALE-2 | A receipt names an older revision or base | It does not release the dependent | `domain.MergeExpectation.Revision`, `domain.MergeReceipt.Revision` | integration stack | `TestIntegrationContractBaseAdvanceBlocksStaleRound` |
| RESTART-1 | The daemon restarts with items pending, claimed and unknown | Each item still ends once and the batch completes | `daemon.RunQueueDispatchOnce` over a reopened store | integration stack | `TestIntegrationPlacementTwoHosts150Durable`, `TestUnknownStartRestart` |
| CAP-1 | More tasks are ready than there are slots | Per host, live claims never exceed slots minus reserved, and heavy claims never exceed heavy slots | `placement.Policy.Plan` | integration stack | `TestPlacementContract150` |
| CAP-2 | An account budget is exhausted | Its tasks wait with an `account_limit` reason while other accounts keep flowing | `placement.Quotas`, `placement.Budget` | integration stack | `TestScopeAndBudgets` |
| CAP-3 | The plan gets fewer slots than there are ready tasks | At most that many are selected and the rest are a shortfall | the `slots` parameter of `domain.PlanQueue` | integration stack | `TestAO512CapacityAndReserveBoundaries` |
| HOST-1 | A Windows task is ready and `win-1` is full | It waits with a reason and is never started on `linux-1` or `mac-1` | `placement.compatible`, `placement.Policy.Plan` | integration stack | none; existing contracts use two hosts |
| HOST-2 | `win-1` is unhealthy or under pressure | Its 48 tasks wait with a reason while `linux-1` and `mac-1` keep draining | `placement.Policy.inspect` | integration stack | `TestPressureRecovery`, on two hosts |
| HOST-3 | 150 tasks go through eleven usable slots on three hosts | Per-host totals are 51, 51 and 48, and each task is placed once | `placement.Policy.Plan`, `daemon.RunQueueDispatchOnce` | integration stack | none; existing contracts expect a 60/90 split on two hosts |
| ISO-1 | The whole batch is dispatched with a synthetic harness | No worker, provider, network or daemon call | the injected harness of `session.Service.Spawn`, `daemon.RunQueueDispatchOnce` | integration stack | `TestIntegrationOrchestrationEntrypointDispatch` |

## The #555 checkpoint and the integration stack disagree on an expired lease

Read from the signatures, not executed. S1 still has the bulk release and the
`CompleteBatchIntakeItem` that takes no attempt.

- The #555 checkpoint has `store.ReleaseExpiredBatchIntakeItemLeases`, which
  returns expired leases in bulk, and its `CompleteBatchIntakeItem` and
  `FailBatchIntakeItem` take no attempt.
- The integration stack drops the bulk release and adds
  `store.ReleaseBatchIntakeItemLease` for one exact attempt, and both outcome
  methods take the attempt.

FALSE-1 and FALSE-3 can only be written against the integration stack. Against
the #555 checkpoint, S1 included, they would need the opposite expectation.

## Run and isolation

```sh
cd backend
GOPROXY=off go test -p 1 ./internal/qaqueue/ -count=1
GOPROXY=off go vet ./internal/qaqueue/
```

Both ran offline on the base commit with the caches already on the machine.

The tests call four things of their own: `synthTasks`, `fakeHosts`, `fitsHost`
and `byOS`, plus `domain.StartUnlessHeld`. On the first checkpoint the test
binary was also checked with `go list -deps` and under a `sandbox-exec` profile
that denies all network access. Neither check was repeated on this branch.
