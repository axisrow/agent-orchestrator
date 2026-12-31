package qaqueue

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// One local fake host for the S4 MVP lifecycle. The synthetic adapter below
// never touches a runtime, daemon, provider, network or real session: the
// only durable state is the temporary SQLite store the fixtures already use.
var mvpHost = fakeHost{ID: "local-1", OS: "linux", Harnesses: []string{"claude", "codex"}, Slots: 6, Reserved: 1, HeavySlots: 2}

const mvpBatch = "batch-689-mvp"

func mvpTasks() []synthTask {
	requires := map[string][]string{"M3": {"M1"}, "M4": {"M2"}, "M5": {"M3", "M4"}, "M6": {"M5"}}
	tasks := make([]synthTask, 0, 6)
	for _, id := range []string{"M1", "M2", "M3", "M4", "M5", "M6"} {
		tasks = append(tasks, synthTask{ID: id, Issue: "demo/repo#" + id, Priority: 7 - len(tasks), OS: mvpHost.OS, Harness: "claude", Requires: requires[id]})
	}
	return tasks
}

func mvpPlan(tasks []synthTask) []domain.BatchIntakeItem {
	items := make([]domain.BatchIntakeItem, 0, len(tasks))
	for _, task := range tasks {
		items = append(items, domain.BatchIntakeItem{
			ID:                   domain.BatchIntakeItemID(task.ID),
			BatchID:              mvpBatch,
			ProjectID:            intakeProject,
			SpawnClientRequestID: task.Issue,
			Prompt:               "Do " + task.Issue,
			Status:               domain.BatchIntakePending,
			CreatedAt:            intakeNow,
			UpdatedAt:            intakeNow,
			Plan: &domain.BatchIntakePlanFacts{
				Repository:   "demo/repo",
				Revision:     "r1",
				Harness:      task.Harness,
				AllowedHosts: []string{mvpHost.ID},
				Needs:        dependencies(task),
				SpawnIssue:   task.Issue,
			},
		})
	}
	return items
}

// fakeAdapter is the isolated synthetic host: it records launches and runs
// nothing. A lease retry may hand a row out again; the durable store still
// owes exactly one final state per task.
type fakeAdapter struct {
	host     fakeHost
	launched map[string]int
}

func (a *fakeAdapter) fits(item domain.BatchIntakeItem) bool {
	return item.Plan != nil && slices.Contains(item.Plan.AllowedHosts, a.host.ID) && slices.Contains(a.host.Harnesses, item.Plan.Harness)
}

func (a *fakeAdapter) launch(item domain.BatchIntakeItem) {
	a.launched[string(item.ID)]++
}

func TestLocalHostLifecycleResumesWithoutDuplicateOwnership(t *testing.T) {
	store, dir := openIntakeStore(t)
	ctx := context.Background()
	adapter := &fakeAdapter{host: mvpHost, launched: map[string]int{}}
	plan := mvpPlan(mvpTasks())

	returned, err := store.EnqueueBatchIntake(ctx, plan)
	if err != nil || len(returned) != 6 {
		t.Fatalf("submit: n=%d err=%v, want 6 durable rows", len(returned), err)
	}

	confirmed := func(id string, _ domain.TaskCriterion) bool {
		row, ok, err := store.GetBatchIntakeItem(ctx, domain.BatchIntakeItemID(id))
		return err == nil && ok && row.Status == domain.BatchIntakeDone
	}
	gate := func(row domain.BatchIntakeItem) bool {
		_, ok := domain.StartUnlessHeld(row.Plan.Needs, confirmed, func() {})
		return ok
	}

	rows, err := store.ListBatchIntakeItems(ctx, mvpBatch)
	if err != nil || len(rows) != 6 {
		t.Fatalf("list after submit: n=%d err=%v", len(rows), err)
	}
	for i, row := range rows {
		if row.ID != plan[i].ID || row.Status != domain.BatchIntakePending || !reflect.DeepEqual(row.Plan, plan[i].Plan) {
			t.Fatalf("row %d = %s/%s, want %s pending with its submitted facts", i, row.ID, row.Status, plan[i].ID)
		}
		if want := len(row.Plan.Needs) == 0; gate(row) != want {
			t.Fatalf("%s: gate released=%v with %d dependencies, before any completion", row.ID, !want, len(row.Plan.Needs))
		}
	}

	// First pass: the two roots claim and start, their dependents stay pending.
	first, ok, err := store.ClaimNextBatchIntakeItem(ctx, intakeNow, intakeNow.Add(5*time.Minute))
	if err != nil || !ok || first.ID != "M1" || first.AttemptCount != 1 {
		t.Fatalf("claim 1: ok=%v id=%s attempt=%d err=%v, want M1 as attempt 1", ok, first.ID, first.AttemptCount, err)
	}
	firstRow, ok, err := store.GetBatchIntakeItem(ctx, first.ID)
	if err != nil || !ok || !adapter.fits(firstRow) {
		t.Fatalf("claimed M1 is not compatible with %s: ok=%v err=%v", mvpHost.ID, ok, err)
	}
	adapter.launch(first)
	second, ok, err := store.ClaimNextBatchIntakeItem(ctx, intakeNow, intakeNow.Add(30*time.Second))
	if err != nil || !ok || second.ID != "M2" || second.AttemptCount != 1 {
		t.Fatalf("claim 2: ok=%v id=%s attempt=%d err=%v, want M2 in flight", ok, second.ID, second.AttemptCount, err)
	}
	if rollup, err := store.BatchIntakeRollup(ctx, mvpBatch); err != nil || rollup != (domain.BatchIntakeRollup{Pending: 4, Claimed: 2}) {
		t.Fatalf("rollup after pass 1 = %+v err=%v, want 4 pending and 2 claimed", rollup, err)
	}

	// Restart: reopen the store, then re-submit the same plan. The duplicate
	// adds no row, no fact and no launch.
	restartAt := intakeNow.Add(2 * time.Minute)
	store = reopenIntakeStore(t, store, dir)
	if _, err := store.EnqueueBatchIntake(ctx, plan); err != nil {
		t.Fatalf("duplicate submission: %v", err)
	}
	rows, err = store.ListBatchIntakeItems(ctx, mvpBatch)
	if err != nil || len(rows) != 6 {
		t.Fatalf("rows after duplicate: n=%d err=%v, want 6", len(rows), err)
	}
	for i, row := range rows {
		if !reflect.DeepEqual(row.Plan, plan[i].Plan) {
			t.Fatalf("%s changed its facts on duplicate submission", row.ID)
		}
	}
	if len(adapter.launched) != 1 || adapter.launched["M1"] != 1 {
		t.Fatalf("launches after duplicate %v, want only M1 once", adapter.launched)
	}

	// M1's lease survived the restart and is not handed out twice. M2's
	// lease expired with no session: its outcome is unknown, so the row
	// stays claimed durably — it is never re-issued — while independent
	// tasks keep flowing around it.
	session := newIntakeSession(t, store)
	for _, id := range []domain.BatchIntakeItemID{"M3", "M4"} {
		row, ok, err := store.GetBatchIntakeItem(ctx, id)
		if err != nil || !ok || row.Status != domain.BatchIntakePending || gate(row) {
			t.Fatalf("%s must remain pending and held before its prerequisite completes: ok=%v status=%s err=%v", id, ok, row.Status, err)
		}
	}
	if applied, err := store.CompleteBatchIntakeItem(ctx, first.ID, first.AttemptCount, session, restartAt); err != nil || !applied {
		t.Fatalf("settle M1: applied=%v err=%v", applied, err)
	}
	if applied, err := store.CompleteBatchIntakeItem(ctx, first.ID, first.AttemptCount, session, restartAt); err != nil || applied {
		t.Fatalf("M1 settled twice: applied=%v err=%v", applied, err)
	}
	readyM3, ok, err := store.GetBatchIntakeItem(ctx, "M3")
	if err != nil || !ok || readyM3.Status != domain.BatchIntakePending || !gate(readyM3) || !adapter.fits(readyM3) {
		t.Fatalf("M3 must be eligible and compatible after M1: ok=%v status=%s err=%v", ok, readyM3.Status, err)
	}
	heldM4, ok, err := store.GetBatchIntakeItem(ctx, "M4")
	if err != nil || !ok || heldM4.Status != domain.BatchIntakePending || gate(heldM4) {
		t.Fatalf("M4 must remain pending and held by M2: ok=%v status=%s err=%v", ok, heldM4.Status, err)
	}
	flowed, ok, err := store.ClaimNextBatchIntakeItem(ctx, restartAt, restartAt.Add(time.Minute))
	if err != nil || !ok || flowed.ID != "M3" || flowed.AttemptCount != 1 {
		t.Fatalf("claim after restart must flow past the held M2: ok=%v id=%s attempt=%d err=%v", ok, flowed.ID, flowed.AttemptCount, err)
	}
	adapter.launch(flowed)
	if applied, err := store.CompleteBatchIntakeItem(ctx, flowed.ID, flowed.AttemptCount, session, restartAt); err != nil || !applied {
		t.Fatalf("settle M3: applied=%v err=%v", applied, err)
	}
	heldM2, ok, err := store.GetBatchIntakeItem(ctx, "M2")
	if err != nil || !ok || heldM2.Status != domain.BatchIntakeClaimed || heldM2.AttemptCount != 1 {
		t.Fatalf("held M2 = %#v ok=%v err=%v, want the expired lease held durably", heldM2, ok, err)
	}

	// The one explicitly confirmed no-effect release returns M2 to pending
	// for exactly one retry as attempt two; a stale or repeated release is
	// a no-op, and the retried row settles with its persisted facts.
	if released, err := store.ReleaseBatchIntakeItem(ctx, "M2", 1, "lease expired without confirmed effect", restartAt); err != nil || !released {
		t.Fatalf("explicit no-effect release of M2: %v %v", released, err)
	}
	retried, ok, err := store.ClaimNextBatchIntakeItem(ctx, restartAt, restartAt.Add(time.Minute))
	if err != nil || !ok || retried.ID != "M2" || retried.AttemptCount != 2 {
		t.Fatalf("claim after explicit release: ok=%v id=%s attempt=%d err=%v, want M2 as attempt 2", ok, retried.ID, retried.AttemptCount, err)
	}
	adapter.launch(retried)
	for _, stale := range []int64{1, 0} {
		if applied, err := store.CompleteBatchIntakeItem(ctx, retried.ID, stale, session, restartAt); err != nil || applied {
			t.Fatalf("stale attempt %d completed M2: applied=%v err=%v", stale, applied, err)
		}
		if applied, err := store.FailBatchIntakeItem(ctx, retried.ID, stale, "late failure", restartAt); err != nil || applied {
			t.Fatalf("stale attempt %d failed M2: applied=%v err=%v", stale, applied, err)
		}
	}
	if applied, err := store.CompleteBatchIntakeItem(ctx, retried.ID, retried.AttemptCount, session, restartAt); err != nil || !applied {
		t.Fatalf("settle M2 retry: applied=%v err=%v", applied, err)
	}
	if applied, err := store.CompleteBatchIntakeItem(ctx, retried.ID, retried.AttemptCount, session, restartAt); err != nil || applied {
		t.Fatalf("settled M2 retry settled twice: applied=%v err=%v", applied, err)
	}

	// The rest drains in stored order, each task gated, launched and settled once.
	drainAt := restartAt.Add(time.Minute)
	for _, want := range []string{"M4", "M5", "M6"} {
		rows, err := store.ListBatchIntakeItems(ctx, mvpBatch)
		if err != nil {
			t.Fatalf("list before %s: %v", want, err)
		}
		var head domain.BatchIntakeItem
		for _, row := range rows {
			if row.Status == domain.BatchIntakePending {
				head = row
				break
			}
		}
		if head.ID != domain.BatchIntakeItemID(want) {
			t.Fatalf("next pending = %s, want %s in stored order", head.ID, want)
		}
		if !gate(head) {
			t.Fatalf("%s still held with every dependency done", want)
		}
		item, ok, err := store.ClaimNextBatchIntakeItem(ctx, drainAt, drainAt.Add(time.Minute))
		if err != nil || !ok || item.ID != domain.BatchIntakeItemID(want) || item.AttemptCount != 1 {
			t.Fatalf("claim %s: ok=%v id=%s attempt=%d err=%v", want, ok, item.ID, item.AttemptCount, err)
		}
		itemRow, ok, err := store.GetBatchIntakeItem(ctx, item.ID)
		if err != nil || !ok || !adapter.fits(itemRow) {
			t.Fatalf("claimed %s is not compatible with %s: ok=%v err=%v", want, mvpHost.ID, ok, err)
		}
		adapter.launch(item)
		if applied, err := store.CompleteBatchIntakeItem(ctx, item.ID, item.AttemptCount, newIntakeSession(t, store), drainAt); err != nil || !applied {
			t.Fatalf("settle %s: applied=%v err=%v", want, applied, err)
		}
	}

	// Final ledger: one explicit final state per task, one launch per task,
	// and the one pre-start retry visible only in M2's attempt count.
	rollup, err := store.BatchIntakeRollup(ctx, mvpBatch)
	if err != nil || rollup != (domain.BatchIntakeRollup{Done: 6}) {
		dump, _ := store.ListBatchIntakeItems(ctx, mvpBatch)
		t.Fatalf("final rollup = %+v err=%v, rows=%+v", rollup, err, dump)
	}
	rows, err = store.ListBatchIntakeItems(ctx, mvpBatch)
	if err != nil || len(rows) != 6 {
		t.Fatalf("final list: n=%d err=%v", len(rows), err)
	}
	attempts := map[string]int64{"M1": 1, "M2": 2, "M3": 1, "M4": 1, "M5": 1, "M6": 1}
	for i, row := range rows {
		if row.Status != domain.BatchIntakeDone || row.SessionID == nil || row.AttemptCount != attempts[string(row.ID)] || !reflect.DeepEqual(row.Plan, plan[i].Plan) {
			t.Fatalf("final row %s: status=%s attempt=%d session=%v, want done once with its facts", row.ID, row.Status, row.AttemptCount, row.SessionID)
		}
		if adapter.launched[string(row.ID)] != 1 {
			t.Fatalf("%s launched %d times, want exactly one launch", row.ID, adapter.launched[string(row.ID)])
		}
	}
}
