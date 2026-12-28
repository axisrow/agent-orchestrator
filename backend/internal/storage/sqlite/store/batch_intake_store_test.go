package store_test

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

var batchIntakeNow = time.Date(2026, time.December, 28, 10, 0, 0, 0, time.UTC)

func batchIntakePlan(batch string, count int) []domain.BatchIntakeItem {
	items := make([]domain.BatchIntakeItem, 0, count)
	for i := 1; i <= count; i++ {
		items = append(items, domain.BatchIntakeItem{
			ID:                   domain.BatchIntakeItemID(batch + "-item-" + strconv.Itoa(i)),
			BatchID:              batch,
			ProjectID:            "batched",
			SpawnClientRequestID: batch + ":item-" + strconv.Itoa(i),
			Prompt:               "Do task " + strconv.Itoa(i),
			Status:               domain.BatchIntakePending,
			CreatedAt:            batchIntakeNow,
			UpdatedAt:            batchIntakeNow,
		})
	}
	return items
}

func seedBatchSession(t *testing.T, store *sqlite.Store, project string) domain.SessionRecord {
	t.Helper()
	created, err := store.CreateSession(context.Background(), sampleRecord(project))
	if err != nil {
		t.Fatalf("seed session: %v", err)
	}
	return created
}

// Enqueue must persist the whole plan atomically and resolve a re-submitted
// plan to the same durable rows: a duplicate client request id never becomes a
// second item.
func TestBatchIntakeEnqueueIsIdempotentByClientRequest(t *testing.T) {
	store := newTestStore(t)
	seedProject(t, store, "batched")
	ctx := context.Background()

	plan := batchIntakePlan("batch-1", 3)
	created, err := store.EnqueueBatchIntake(ctx, plan)
	if err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}
	for i, item := range created {
		if item.ID != plan[i].ID || item.Status != domain.BatchIntakePending {
			t.Fatalf("created[%d] = %s/%s, want %s/pending", i, item.ID, item.Status, plan[i].ID)
		}
	}
	items, err := store.ListBatchIntakeItems(ctx, "batch-1")
	if err != nil || len(items) != 3 {
		t.Fatalf("ListBatchIntakeItems: n=%d err=%v", len(items), err)
	}
	if items[0].Prompt != "Do task 1" || items[0].ProjectID != "batched" {
		t.Fatalf("round trip lost fields: %#v", items[0])
	}

	resubmitted := batchIntakePlan("batch-1", 3)
	resubmitted[0].ID = "batch-1-other"
	replay, err := store.EnqueueBatchIntake(ctx, resubmitted)
	if err != nil {
		t.Fatalf("replay EnqueueBatchIntake: %v", err)
	}
	if replay[0].ID != plan[0].ID {
		t.Fatalf("replay resolved to %q, want existing %q", replay[0].ID, plan[0].ID)
	}
	after, err := store.ListBatchIntakeItems(ctx, "batch-1")
	if err != nil || len(after) != 3 {
		t.Fatalf("after replay ListBatchIntakeItems: n=%d err=%v", len(after), err)
	}
	rollup, err := store.BatchIntakeRollup(ctx, "batch-1")
	if err != nil || rollup != (domain.BatchIntakeRollup{Pending: 3}) {
		t.Fatalf("rollup = %+v err=%v", rollup, err)
	}
}

// The claimable predicate must not serialize independent items of one batch:
// consecutive claims lease distinct items, and a live lease is never handed
// out a second time.
func TestBatchIntakeClaimsAreIndependentWhileLeaseLive(t *testing.T) {
	store := newTestStore(t)
	seedProject(t, store, "batched")
	ctx := context.Background()
	if _, err := store.EnqueueBatchIntake(ctx, batchIntakePlan("batch-1", 3)); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}
	leaseEnd := batchIntakeNow.Add(2 * time.Minute)

	first, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, leaseEnd)
	if err != nil || !ok || first.ID != "batch-1-item-1" || first.AttemptCount != 1 || first.LeaseExpiresAt == nil {
		t.Fatalf("first claim: ok=%v id=%s err=%v", ok, first.ID, err)
	}
	second, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, leaseEnd)
	if err != nil || !ok || second.ID != "batch-1-item-2" {
		t.Fatalf("second claim: ok=%v id=%s err=%v", ok, second.ID, err)
	}
	third, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, leaseEnd)
	if err != nil || !ok || third.ID != "batch-1-item-3" {
		t.Fatalf("third claim: ok=%v id=%s err=%v", ok, third.ID, err)
	}
	again, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow.Add(time.Second), leaseEnd)
	if err != nil || ok || again.ID != "" {
		t.Fatalf("live lease handed out again: ok=%v id=%s err=%v", ok, again.ID, err)
	}
}

// batchIntakeOutcome is the fixed result the deterministic mock records for
// one item id.
type batchIntakeOutcome struct {
	fail      bool
	message   string
	sessionID domain.SessionID
}

// runDeterministicBatchIntakeMock drains the queue against a fixed per-item
// result map: same item id, same recorded result, no clocks or randomness. A
// failing item never blocks unrelated items.
func runDeterministicBatchIntakeMock(t *testing.T, store *sqlite.Store, outcomes map[domain.BatchIntakeItemID]batchIntakeOutcome, now, leaseEnd time.Time) int {
	t.Helper()
	ctx := context.Background()
	dispatched := 0
	for {
		item, ok, err := store.ClaimNextBatchIntakeItem(ctx, now, leaseEnd)
		if err != nil {
			t.Fatalf("ClaimNextBatchIntakeItem: %v", err)
		}
		if !ok {
			return dispatched
		}
		outcome, planned := outcomes[item.ID]
		if !planned {
			t.Fatalf("no deterministic outcome planned for %s", item.ID)
		}
		if outcome.fail {
			if applied, err := store.FailBatchIntakeItem(ctx, item.ID, outcome.message, now); err != nil || !applied {
				t.Fatalf("FailBatchIntakeItem %s: applied=%v err=%v", item.ID, applied, err)
			}
		} else {
			if applied, err := store.CompleteBatchIntakeItem(ctx, item.ID, outcome.sessionID, now); err != nil || !applied {
				t.Fatalf("CompleteBatchIntakeItem %s: applied=%v err=%v", item.ID, applied, err)
			}
		}
		dispatched++
	}
}

// A middle-item failure must be recorded terminally while unrelated items of
// the same batch complete with their own confirmed sessions; the read-time
// rollup reflects the per-item outcomes.
func TestBatchIntakeDeterministicPerItemResults(t *testing.T) {
	store := newTestStore(t)
	seedProject(t, store, "batched")
	ctx := context.Background()
	if _, err := store.EnqueueBatchIntake(ctx, batchIntakePlan("batch-1", 3)); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}
	sessionA := seedBatchSession(t, store, "batched")
	sessionB := seedBatchSession(t, store, "batched")

	outcomes := map[domain.BatchIntakeItemID]batchIntakeOutcome{
		"batch-1-item-1": {sessionID: sessionA.ID},
		"batch-1-item-2": {fail: true, message: "worktree gate refused branch"},
		"batch-1-item-3": {sessionID: sessionB.ID},
	}
	dispatched := runDeterministicBatchIntakeMock(t, store, outcomes, batchIntakeNow, batchIntakeNow.Add(2*time.Minute))
	if dispatched != 3 {
		t.Fatalf("dispatched %d items, want 3", dispatched)
	}

	rollup, err := store.BatchIntakeRollup(ctx, "batch-1")
	if err != nil || rollup != (domain.BatchIntakeRollup{Done: 2, Failed: 1}) {
		t.Fatalf("rollup = %+v err=%v", rollup, err)
	}
	failed, ok, err := store.GetBatchIntakeItem(ctx, "batch-1-item-2")
	if err != nil || !ok || failed.Status != domain.BatchIntakeFailed || failed.ErrorMessage != "worktree gate refused branch" || failed.SessionID != nil || failed.FinishedAt == nil {
		t.Fatalf("failed item = %#v ok=%v err=%v", failed, ok, err)
	}
	done, ok, err := store.GetBatchIntakeItem(ctx, "batch-1-item-1")
	if err != nil || !ok || done.Status != domain.BatchIntakeDone || done.SessionID == nil || *done.SessionID != sessionA.ID {
		t.Fatalf("done item = %#v ok=%v err=%v", done, ok, err)
	}
	byRequest, ok, err := store.GetBatchIntakeItemByClientRequest(ctx, "batch-1:item-3")
	if err != nil || !ok || byRequest.ID != "batch-1-item-3" || byRequest.SessionID == nil || *byRequest.SessionID != sessionB.ID {
		t.Fatalf("by client request = %#v ok=%v err=%v", byRequest, ok, err)
	}
}

// A dispatch crash must not lose or duplicate the item: a live lease blocks a
// second claim, the expired lease is released back to pending, and the item is
// claimed again as attempt two.
func TestBatchIntakeLeaseExpiryReleasesWithoutDuplicateDispatch(t *testing.T) {
	store := newTestStore(t)
	seedProject(t, store, "batched")
	ctx := context.Background()
	if _, err := store.EnqueueBatchIntake(ctx, batchIntakePlan("batch-1", 1)); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}

	first, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, batchIntakeNow.Add(2*time.Minute))
	if err != nil || !ok || first.ID != "batch-1-item-1" {
		t.Fatalf("first claim: ok=%v id=%s err=%v", ok, first.ID, err)
	}
	again, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow.Add(time.Second), batchIntakeNow.Add(3*time.Minute))
	if err != nil || ok || again.ID != "" {
		t.Fatalf("live lease handed out again: ok=%v id=%s err=%v", ok, again.ID, err)
	}
	released, err := store.ReleaseExpiredBatchIntakeItemLeases(ctx, "lease expired", batchIntakeNow.Add(3*time.Minute))
	if err != nil || released != 1 {
		t.Fatalf("release: n=%d err=%v", released, err)
	}
	item, ok, err := store.GetBatchIntakeItem(ctx, first.ID)
	if err != nil || !ok || item.Status != domain.BatchIntakePending || item.ErrorMessage != "lease expired" || item.ClaimedAt != nil {
		t.Fatalf("released item = %#v ok=%v err=%v", item, ok, err)
	}
	second, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow.Add(3*time.Minute), batchIntakeNow.Add(5*time.Minute))
	if err != nil || !ok || second.ID != first.ID || second.AttemptCount != 2 {
		t.Fatalf("reclaim: ok=%v id=%s attempt=%d err=%v", ok, second.ID, second.AttemptCount, err)
	}
}

// An item claimed before a daemon restart must survive the restart with its
// lease intact and resolve afterwards.
func TestBatchIntakeSurvivesStoreReopen(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	seedProject(t, store, "batched")
	ctx := context.Background()
	if _, err := store.EnqueueBatchIntake(ctx, batchIntakePlan("batch-1", 1)); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}
	if _, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, batchIntakeNow.Add(2*time.Minute)); err != nil || !ok {
		t.Fatalf("claim before restart: ok=%v err=%v", ok, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	reopened, err := sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	item, ok, err := reopened.GetBatchIntakeItem(ctx, "batch-1-item-1")
	if err != nil || !ok || item.Status != domain.BatchIntakeClaimed || item.AttemptCount != 1 {
		t.Fatalf("after reopen: %#v ok=%v err=%v", item, ok, err)
	}
	session := seedBatchSession(t, reopened, "batched")
	if applied, err := reopened.CompleteBatchIntakeItem(ctx, item.ID, session.ID, batchIntakeNow.Add(time.Minute)); err != nil || !applied {
		t.Fatalf("complete after reopen: applied=%v err=%v", applied, err)
	}
	after, ok, err := reopened.GetBatchIntakeItem(ctx, item.ID)
	if err != nil || !ok || after.Status != domain.BatchIntakeDone || after.SessionID == nil || *after.SessionID != session.ID {
		t.Fatalf("resolved item = %#v ok=%v err=%v", after, ok, err)
	}
}
