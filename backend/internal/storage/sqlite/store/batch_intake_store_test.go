package store_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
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

// Without actual bound capacity, nominally distinct items must not
// admit a second live claim, even through the separate reservation entry.
func TestBatchIntakeClaimRetainsSingleSlotUntilExplicitSettlement(t *testing.T) {
	store := newTestStore(t)
	seedProject(t, store, "batched")
	ctx := context.Background()
	items := batchIntakePlan("batch-1", 3)
	for i := range items {
		items[i].Plan = &domain.BatchIntakePlanFacts{
			Repository: "owner/repo", Revision: "revision", Worktree: "nominal-" + strconv.Itoa(i),
		}
	}
	if _, err := store.EnqueueBatchIntake(ctx, items); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}
	leaseEnd := batchIntakeNow.Add(2 * time.Minute)
	first, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, batchIntakeNow, leaseEnd)
	if err != nil || !ok || first.ID != "batch-1-item-1" || first.AttemptCount != 1 || first.LeaseExpiresAt == nil {
		t.Fatalf("first claim: ok=%v id=%s err=%v", ok, first.ID, err)
	}
	// The first claim is unlinked; even expiry alone is not proof of no effects.
	for _, at := range []time.Time{batchIntakeNow, leaseEnd.Add(time.Second)} {
		if next, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, at, at.Add(time.Minute), first.ID); err != nil || ok || next.ID != "" {
			t.Fatalf("unsettled first claim admitted sibling: %#v ok=%v err=%v", next, ok, err)
		}
	}
	session := seedBatchSession(t, store, "batched")
	if applied, err := store.MarkBatchIntakeItemStarted(ctx, first.ID, first.AttemptCount, session.ID, batchIntakeNow); err != nil || !applied {
		t.Fatalf("link first: applied=%v err=%v", applied, err)
	}
	if next, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, batchIntakeNow, leaseEnd); err != nil || ok || next.ID != "" {
		t.Fatalf("linked first claim admitted sibling: %#v ok=%v err=%v", next, ok, err)
	}
	if applied, err := store.CompleteBatchIntakeItem(ctx, first.ID, first.AttemptCount, session.ID, batchIntakeNow); err != nil || !applied {
		t.Fatalf("settle first: applied=%v err=%v", applied, err)
	}
	// Competing dispatch entry points serialize under the same writer
	// transaction; no stale external inspection can admit a second slot.
	type result struct {
		item domain.BatchIntakeItem
		ok   bool
		err  error
	}
	begin := make(chan struct{})
	results := make(chan result, 2)
	go func() {
		<-begin
		item, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, batchIntakeNow, leaseEnd)
		results <- result{item, ok, err}
	}()
	go func() {
		<-begin
		item, ok, err := store.ReserveBatchIntakeItem(ctx, "batch-1", batchIntakeNow, leaseEnd, func(pending []domain.BatchIntakeItem) domain.BatchIntakeItemID {
			return pending[0].ID
		})
		results <- result{item, ok, err}
	}()
	close(begin)
	claimed := 0
	for i := 0; i < 2; i++ {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.ok {
			claimed++
			if r.item.ID != "batch-1-item-2" {
				t.Fatalf("wrong next claim: %#v", r.item)
			}
		}
	}
	if claimed != 1 {
		t.Fatalf("got %d competing claims, want one", claimed)
	}
}

// The daemon-only previous receipt is available during the new claim, while
// the generic per-item primitive retains its existing cleared-row contract.
func TestBatchIntakeClaimIfIdleReturnsOnlyInternalPriorReceipt(t *testing.T) {
	store := newTestStore(t)
	seedProject(t, store, "batched")
	ctx := context.Background()
	if _, err := store.EnqueueBatchIntake(ctx, batchIntakePlan("receipt", 1)); err != nil {
		t.Fatal(err)
	}
	end := batchIntakeNow.Add(time.Minute)
	first, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, batchIntakeNow, end)
	if err != nil || !ok || first.ErrorMessage != "" {
		t.Fatalf("first claim: %#v %v %v", first, ok, err)
	}
	const receipt = "waiting on unconfirmed dependency (not dispatched)"
	if applied, err := store.ReleaseBatchIntakeItem(ctx, first.ID, first.AttemptCount, receipt, batchIntakeNow); err != nil || !applied {
		t.Fatalf("hold: %v %v", applied, err)
	}
	next, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, batchIntakeNow, end)
	if err != nil || !ok || next.AttemptCount != 2 || next.ErrorMessage != receipt {
		t.Fatalf("daemon claim lost prior receipt: %#v %v %v", next, ok, err)
	}
	persisted, ok, err := store.GetBatchIntakeItem(ctx, first.ID)
	if err != nil || !ok || persisted.ErrorMessage != "" {
		t.Fatalf("internal receipt leaked to persisted claimed row: %#v %v %v", persisted, ok, err)
	}
	if applied, err := store.ReleaseBatchIntakeItem(ctx, next.ID, next.AttemptCount, receipt, batchIntakeNow); err != nil || !applied {
		t.Fatalf("hold: %v %v", applied, err)
	}
	generic, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, end)
	if err != nil || !ok || generic.AttemptCount != 3 || generic.ErrorMessage != "" {
		t.Fatalf("generic claim leaked internal receipt: %#v %v %v", generic, ok, err)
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
			if applied, err := store.FailBatchIntakeItem(ctx, item.ID, item.AttemptCount, outcome.message, now); err != nil || !applied {
				t.Fatalf("FailBatchIntakeItem %s: applied=%v err=%v", item.ID, applied, err)
			}
		} else {
			if applied, err := store.CompleteBatchIntakeItem(ctx, item.ID, item.AttemptCount, outcome.sessionID, now); err != nil || !applied {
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

// A dispatch crash must not lose or duplicate the item: a live lease blocks
// a second claim, an expired lease stays claimed (expiry is not proof of no
// effect), and only an explicit attempt-bound release returns the row to
// pending for exactly one retry.
func TestBatchIntakeLeaseExpiryHoldsUntilExplicitRelease(t *testing.T) {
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
	expired, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow.Add(3*time.Minute), batchIntakeNow.Add(5*time.Minute))
	if err != nil || ok || expired.ID != "" {
		t.Fatalf("expired lease handed out without explicit release: ok=%v id=%q err=%v", ok, expired.ID, err)
	}
	held, ok, err := store.GetBatchIntakeItem(ctx, first.ID)
	if err != nil || !ok || held.Status != domain.BatchIntakeClaimed || held.AttemptCount != 1 || held.ClaimedAt == nil {
		t.Fatalf("expired lease must stay claimed: %#v ok=%v err=%v", held, ok, err)
	}
	released, err := store.ReleaseBatchIntakeItem(ctx, first.ID, first.AttemptCount, "lease expired", batchIntakeNow.Add(3*time.Minute))
	if err != nil || !released {
		t.Fatalf("explicit release: %v err=%v", released, err)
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
	if applied, err := reopened.CompleteBatchIntakeItem(ctx, item.ID, item.AttemptCount, session.ID, batchIntakeNow.Add(time.Minute)); err != nil || !applied {
		t.Fatalf("complete after reopen: applied=%v err=%v", applied, err)
	}
	after, ok, err := reopened.GetBatchIntakeItem(ctx, item.ID)
	if err != nil || !ok || after.Status != domain.BatchIntakeDone || after.SessionID == nil || *after.SessionID != session.ID {
		t.Fatalf("resolved item = %#v ok=%v err=%v", after, ok, err)
	}
}

// A lease that expired and was claimed again belongs to the new attempt
// only: the old attempt can neither complete nor fail the row, before or
// after a store reopen, and the current attempt settles it exactly once.
func TestBatchIntakeStaleAttemptCannotSettleAReclaimedItem(t *testing.T) {
	ctx := context.Background()
	at := batchIntakeNow.Add(3 * time.Minute)
	for _, tc := range []struct {
		name   string
		want   domain.BatchIntakeStatus
		settle func(store *sqlite.Store, item domain.BatchIntakeItem, session domain.SessionRecord) (bool, error)
		check  func(t *testing.T, row domain.BatchIntakeItem, session domain.SessionRecord)
	}{
		{
			name: "complete",
			want: domain.BatchIntakeDone,
			settle: func(store *sqlite.Store, item domain.BatchIntakeItem, session domain.SessionRecord) (bool, error) {
				return store.CompleteBatchIntakeItem(ctx, item.ID, item.AttemptCount, session.ID, at)
			},
			check: func(t *testing.T, row domain.BatchIntakeItem, session domain.SessionRecord) {
				if row.SessionID == nil || *row.SessionID != session.ID {
					t.Fatalf("done row lost its session: %#v", row)
				}
			},
		},
		{
			name: "fail",
			want: domain.BatchIntakeFailed,
			settle: func(store *sqlite.Store, item domain.BatchIntakeItem, session domain.SessionRecord) (bool, error) {
				return store.FailBatchIntakeItem(ctx, item.ID, item.AttemptCount, "dispatch refused", at)
			},
			check: func(t *testing.T, row domain.BatchIntakeItem, session domain.SessionRecord) {
				if row.ErrorMessage != "dispatch refused" || row.SessionID != nil {
					t.Fatalf("failed row = %#v", row)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			store, err := sqlitetest.Open(dir)
			if err != nil {
				t.Fatalf("open store: %v", err)
			}
			seedProject(t, store, "batched")
			if _, err := store.EnqueueBatchIntake(ctx, batchIntakePlan("reclaimed", 1)); err != nil {
				t.Fatalf("EnqueueBatchIntake: %v", err)
			}
			stale, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, batchIntakeNow.Add(time.Second))
			if err != nil || !ok || stale.AttemptCount != 1 {
				t.Fatalf("first claim: ok=%v attempt=%d err=%v", ok, stale.AttemptCount, err)
			}
			// Fail-closed fencing: the expired lease is never re-issued by
			// the FIFO claim; only the explicitly confirmed no-effect
			// release returns the row to pending for exactly one retry.
			heldAgain, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow.Add(2*time.Second), batchIntakeNow.Add(time.Hour))
			if err != nil || ok || heldAgain.ID != "" {
				t.Fatalf("an expired lease was re-issued without an explicit release: %+v ok=%v err=%v", heldAgain, ok, err)
			}
			if released, err := store.ReleaseBatchIntakeItem(ctx, stale.ID, stale.AttemptCount, "lease expired without confirmed effect", batchIntakeNow.Add(2*time.Second)); err != nil || !released {
				t.Fatalf("explicit no-effect release: %v %v", released, err)
			}
			current, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow.Add(2*time.Second), batchIntakeNow.Add(time.Hour))
			if err != nil || !ok || current.ID != stale.ID || current.AttemptCount != 2 {
				t.Fatalf("reclaim: ok=%v id=%s attempt=%d err=%v", ok, current.ID, current.AttemptCount, err)
			}
			reopen := func(store *sqlite.Store) *sqlite.Store {
				t.Helper()
				if err := store.Close(); err != nil {
					t.Fatalf("close store: %v", err)
				}
				reopened, err := sqlite.OpenPreMigrated(dir)
				if err != nil {
					t.Fatalf("reopen store: %v", err)
				}
				return reopened
			}

			assertHeldByCurrentAttempt := func(store *sqlite.Store) domain.SessionRecord {
				t.Helper()
				session := seedBatchSession(t, store, "batched")
				for _, attempt := range []int64{stale.AttemptCount, 0} {
					if applied, err := store.CompleteBatchIntakeItem(ctx, stale.ID, attempt, session.ID, at); err != nil || applied {
						t.Fatalf("complete by attempt %d while attempt %d holds the row: applied=%v err=%v", attempt, current.AttemptCount, applied, err)
					}
					if applied, err := store.FailBatchIntakeItem(ctx, stale.ID, attempt, "late failure", at); err != nil || applied {
						t.Fatalf("fail by attempt %d while attempt %d holds the row: applied=%v err=%v", attempt, current.AttemptCount, applied, err)
					}
				}
				row, ok, err := store.GetBatchIntakeItem(ctx, stale.ID)
				if err != nil || !ok || row.Status != domain.BatchIntakeClaimed || row.AttemptCount != current.AttemptCount || row.FinishedAt != nil || row.ErrorMessage != "" || row.SessionID != nil {
					t.Fatalf("row changed by another attempt: %#v ok=%v err=%v", row, ok, err)
				}
				return session
			}
			assertHeldByCurrentAttempt(store)
			store = reopen(store)
			session := assertHeldByCurrentAttempt(store)

			if applied, err := tc.settle(store, current, session); err != nil || !applied {
				t.Fatalf("current attempt must settle the row: applied=%v err=%v", applied, err)
			}
			if applied, err := tc.settle(store, current, session); err != nil || applied {
				t.Fatalf("settled row settled twice: applied=%v err=%v", applied, err)
			}
			store = reopen(store)
			row, ok, err := store.GetBatchIntakeItem(ctx, stale.ID)
			if err != nil || !ok || row.Status != tc.want || row.AttemptCount != current.AttemptCount {
				t.Fatalf("settled row after reopen = %#v ok=%v err=%v, want %s", row, ok, err, tc.want)
			}
			tc.check(t, row, session)
			if applied, err := tc.settle(store, stale, session); err != nil || applied {
				t.Fatalf("stale attempt settled a settled row: applied=%v err=%v", applied, err)
			}
			t.Cleanup(func() { _ = store.Close() })
		})
	}
}

// Once an expired lease is released the released attempt has lost the row:
// it settles nothing, a pending row cannot be failed without a claim, and
// the retry is a new claim that fails with its own attempt.
func TestBatchIntakeReleasedAttemptCannotSettleAndRetryIsANewAttempt(t *testing.T) {
	store := newTestStore(t)
	seedProject(t, store, "batched")
	ctx := context.Background()
	at := batchIntakeNow.Add(3 * time.Minute)
	if _, err := store.EnqueueBatchIntake(ctx, batchIntakePlan("released", 1)); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}
	released, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, batchIntakeNow.Add(time.Second))
	if err != nil || !ok || released.AttemptCount != 1 {
		t.Fatalf("first claim: ok=%v attempt=%d err=%v", ok, released.AttemptCount, err)
	}
	if n, err := store.ReleaseBatchIntakeItem(ctx, released.ID, released.AttemptCount, "lease expired", at); err != nil || !n {
		t.Fatalf("release: n=%v err=%v", n, err)
	}
	session := seedBatchSession(t, store, "batched")
	if applied, err := store.CompleteBatchIntakeItem(ctx, released.ID, released.AttemptCount, session.ID, at); err != nil || applied {
		t.Fatalf("released attempt completed a pending row: applied=%v err=%v", applied, err)
	}
	for _, attempt := range []int64{released.AttemptCount, 0} {
		if applied, err := store.FailBatchIntakeItem(ctx, released.ID, attempt, "late failure", at); err != nil || applied {
			t.Fatalf("attempt %d failed a pending row: applied=%v err=%v", attempt, applied, err)
		}
	}
	pending, ok, err := store.GetBatchIntakeItem(ctx, released.ID)
	if err != nil || !ok || pending.Status != domain.BatchIntakePending || pending.FinishedAt != nil || pending.ErrorMessage != "lease expired" {
		t.Fatalf("pending row = %#v ok=%v err=%v", pending, ok, err)
	}
	retry, ok, err := store.ClaimNextBatchIntakeItem(ctx, at, batchIntakeNow.Add(time.Hour))
	if err != nil || !ok || retry.ID != released.ID || retry.AttemptCount != 2 {
		t.Fatalf("retry claim: ok=%v id=%s attempt=%d err=%v", ok, retry.ID, retry.AttemptCount, err)
	}
	if applied, err := store.FailBatchIntakeItem(ctx, retry.ID, retry.AttemptCount, "dispatch refused", at); err != nil || !applied {
		t.Fatalf("current attempt must fail the row: applied=%v err=%v", applied, err)
	}
	failed, ok, err := store.GetBatchIntakeItem(ctx, retry.ID)
	if err != nil || !ok || failed.Status != domain.BatchIntakeFailed || failed.ErrorMessage != "dispatch refused" || failed.AttemptCount != 2 {
		t.Fatalf("failed row = %#v ok=%v err=%v", failed, ok, err)
	}
}

// Plan facts are written only together with the enqueue that created the row:
// reads return them, a row submitted without facts reads nil, a replay never
// replaces persisted facts, and everything survives a store reopen.
func TestBatchIntakePlanFactsPersistAndSurviveReopen(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	seedProject(t, store, "batched")
	ctx := context.Background()

	plan := batchIntakePlan("batch-facts", 2)
	facts := domain.BatchIntakePlanFacts{
		Repository:     "acme/widgets",
		Revision:       "0123456789abcdef",
		Harness:        "claude-code",
		Provider:       "anthropic",
		Account:        "team-a",
		AllowedHosts:   []string{"local", "remote-b"},
		Needs:          []domain.TaskDependency{{TaskID: "build", Requires: domain.CriterionPRMerged}},
		SpawnIssue:     "https://github.com/acme/widgets/issues/7",
		Worktree:       "/ws/widgets-7",
		Heavy:          true,
		UnknownOutcome: true,
	}
	plan[0].Plan = &facts
	if _, err := store.EnqueueBatchIntake(ctx, plan); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}
	legacy, ok, err := store.GetBatchIntakeItem(ctx, plan[1].ID)
	if err != nil || !ok || legacy.Plan != nil {
		t.Fatalf("row submitted without facts = %#v ok=%v err=%v, want nil plan", legacy, ok, err)
	}

	replay := batchIntakePlan("batch-facts", 2)
	replay[0].Plan = &domain.BatchIntakePlanFacts{Repository: "acme/forged"}
	if _, err := store.EnqueueBatchIntake(ctx, replay); err != nil {
		t.Fatalf("replay EnqueueBatchIntake: %v", err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	reopened, err := sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	items, err := reopened.ListBatchIntakeItems(ctx, "batch-facts")
	if err != nil || len(items) != 2 {
		t.Fatalf("after reopen: n=%d err=%v", len(items), err)
	}
	if !reflect.DeepEqual(items[0].Plan, &facts) {
		t.Fatalf("plan facts after replay and reopen = %#v, want the submitted facts", items[0].Plan)
	}
	if items[1].Plan != nil {
		t.Fatalf("row submitted without facts gained a plan: %#v", items[1].Plan)
	}
	byRequest, ok, err := reopened.GetBatchIntakeItemByClientRequest(ctx, plan[0].SpawnClientRequestID)
	if err != nil || !ok || !reflect.DeepEqual(byRequest.Plan, &facts) {
		t.Fatalf("by client request = %#v ok=%v err=%v", byRequest, ok, err)
	}
}

// Plan facts outlive the lease lifecycle of their row: a stale attempt
// settles nothing, the current attempt completes the row with its facts
// intact, and the settled row keeps them across a store reopen.
func TestBatchIntakePlanFactsSurviveStaleAttemptAndSettle(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	seedProject(t, store, "batched")
	ctx := context.Background()
	at := batchIntakeNow.Add(3 * time.Minute)
	facts := domain.BatchIntakePlanFacts{
		Repository:   "acme/widgets",
		Revision:     "0123456789abcdef",
		AllowedHosts: []string{"local"},
		Needs:        []domain.TaskDependency{{TaskID: "build", Requires: domain.CriterionPRMerged}},
		Heavy:        true,
	}
	plan := batchIntakePlan("batch-settle", 1)
	plan[0].Plan = &facts
	if _, err := store.EnqueueBatchIntake(ctx, plan); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}
	stale, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, batchIntakeNow.Add(time.Second))
	if err != nil || !ok || stale.AttemptCount != 1 {
		t.Fatalf("first claim: ok=%v attempt=%d err=%v", ok, stale.AttemptCount, err)
	}
	// Fail-closed fencing: the expired lease is not re-issued by the FIFO
	// claim; the explicitly attempt-bound release confirms no effect and
	// returns the row to pending for exactly one retry as attempt two.
	if heldAgain, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow.Add(2*time.Second), batchIntakeNow.Add(time.Hour)); err != nil || ok {
		t.Fatalf("an expired lease was re-issued without an explicit release: %+v ok=%v err=%v", heldAgain, ok, err)
	}
	if released, err := store.ReleaseBatchIntakeItem(ctx, stale.ID, stale.AttemptCount, "lease expired without confirmed effect", batchIntakeNow.Add(2*time.Second)); err != nil || !released {
		t.Fatalf("explicit no-effect release: %v %v", released, err)
	}
	current, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow.Add(2*time.Second), batchIntakeNow.Add(time.Hour))
	if err != nil || !ok || current.ID != stale.ID || current.AttemptCount != 2 {
		t.Fatalf("reclaim: ok=%v id=%s attempt=%d err=%v", ok, current.ID, current.AttemptCount, err)
	}
	session := seedBatchSession(t, store, "batched")
	if applied, err := store.CompleteBatchIntakeItem(ctx, stale.ID, stale.AttemptCount, session.ID, at); err != nil || applied {
		t.Fatalf("stale attempt settled the row: applied=%v err=%v", applied, err)
	}
	if applied, err := store.FailBatchIntakeItem(ctx, stale.ID, stale.AttemptCount, "late failure", at); err != nil || applied {
		t.Fatalf("stale attempt failed the row: applied=%v err=%v", applied, err)
	}
	if applied, err := store.CompleteBatchIntakeItem(ctx, current.ID, current.AttemptCount, session.ID, at); err != nil || !applied {
		t.Fatalf("current attempt must settle the row: applied=%v err=%v", applied, err)
	}
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	reopened, err := sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	settled, ok, err := reopened.GetBatchIntakeItem(ctx, current.ID)
	if err != nil || !ok || settled.Status != domain.BatchIntakeDone || settled.SessionID == nil || *settled.SessionID != session.ID || settled.AttemptCount != 2 {
		t.Fatalf("settled row = %#v ok=%v err=%v", settled, ok, err)
	}
	if !reflect.DeepEqual(settled.Plan, &facts) {
		t.Fatalf("plan facts after settle and reopen = %#v, want the submitted facts", settled.Plan)
	}
	items, err := reopened.ListBatchIntakeItems(ctx, "batch-settle")
	if err != nil || len(items) != 1 || !reflect.DeepEqual(items[0].Plan, &facts) {
		t.Fatalf("list after reopen = %#v err=%v", items, err)
	}
	rollup, err := reopened.BatchIntakeRollup(ctx, "batch-settle")
	if err != nil || rollup != (domain.BatchIntakeRollup{Done: 1}) {
		t.Fatalf("rollup = %+v err=%v", rollup, err)
	}
}

// A replay resolves to the row's stored plan facts and writes nothing: it
// cannot add facts to a row submitted without them, cannot replace the facts
// of a row that has them, and never echoes the request's own plan. A new row
// in the same call is stored as submitted.
func TestBatchIntakeReplayReturnsStoredPlanFactsWithoutBackfill(t *testing.T) {
	dir := t.TempDir()
	store, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	seedProject(t, store, "batched")
	ctx := context.Background()
	facts := domain.BatchIntakePlanFacts{
		Repository:   "acme/widgets",
		Revision:     "0123456789abcdef",
		AllowedHosts: []string{"local"},
		Needs:        []domain.TaskDependency{{TaskID: "build", Requires: domain.CriterionPRMerged}},
		Heavy:        true,
	}
	first := batchIntakePlan("batch-replay", 2)
	first[0].Plan = &facts
	if _, err := store.EnqueueBatchIntake(ctx, first); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}

	replay := batchIntakePlan("batch-replay", 3)
	replay[0].Plan = &domain.BatchIntakePlanFacts{Repository: "acme/forged"}
	replay[1].Plan = &domain.BatchIntakePlanFacts{Repository: "acme/late-backfill"}
	replay[2].Plan = &domain.BatchIntakePlanFacts{Repository: "acme/new-row"}
	returned, err := store.EnqueueBatchIntake(ctx, replay)
	if err != nil {
		t.Fatalf("replay EnqueueBatchIntake: %v", err)
	}
	assertStored := func(store *sqlite.Store, returned []domain.BatchIntakeItem) {
		t.Helper()
		want := []*domain.BatchIntakePlanFacts{&facts, nil, replay[2].Plan}
		items, err := store.ListBatchIntakeItems(ctx, "batch-replay")
		if err != nil || len(items) != 3 || len(returned) != 3 {
			t.Fatalf("rows=%d returned=%d err=%v", len(items), len(returned), err)
		}
		for i, item := range items {
			if !reflect.DeepEqual(item.Plan, want[i]) {
				t.Fatalf("stored row %d plan = %#v, want %#v", i, item.Plan, want[i])
			}
			if returned[i].ID != item.ID || !reflect.DeepEqual(returned[i].Plan, want[i]) {
				t.Fatalf("replay returned row %d as id=%s plan=%#v, want stored id=%s plan=%#v", i, returned[i].ID, returned[i].Plan, item.ID, want[i])
			}
		}
	}
	assertStored(store, returned)
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}

	reopened, err := sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer func() { _ = reopened.Close() }()
	assertStored(reopened, returned)
	again, err := reopened.EnqueueBatchIntake(ctx, replay)
	if err != nil {
		t.Fatalf("second replay EnqueueBatchIntake: %v", err)
	}
	assertStored(reopened, again)
}

func TestBatchIntakeCorruptPlanFactsAreNotLegacy(t *testing.T) {
	for _, tc := range []struct{ field, hosts, needs string }{
		{"allowed_hosts", "[", "[]"},
		{"needs", `["worker"]`, "{"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			store := sqlitetest.MustOpenAt(t, dir)
			seedProject(t, store, "batched")
			plan := batchIntakePlan("corrupt", 1)
			plan[0].Plan = &domain.BatchIntakePlanFacts{AllowedHosts: []string{"worker"}}
			if _, err := store.EnqueueBatchIntake(ctx, plan); err != nil {
				t.Fatal(err)
			}
			raw, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "ao.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			if _, err := raw.ExecContext(ctx, "UPDATE batch_intake_plan_facts SET allowed_hosts = ?, needs = ? WHERE item_id = ?", tc.hosts, tc.needs, plan[0].ID); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ListBatchIntakeItems(ctx, plan[0].BatchID); err == nil {
				t.Error("list accepted corrupt plan facts")
			}
			if _, err := store.EnqueueBatchIntake(ctx, plan); err == nil {
				t.Error("replay accepted corrupt plan facts")
			}
			if _, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, batchIntakeNow.Add(time.Minute)); err == nil || ok {
				t.Errorf("claim with corrupt facts: ok=%v err=%v", ok, err)
			}
			var status string
			var attempts int
			if err := raw.QueryRowContext(ctx, "SELECT status, attempt_count FROM batch_intake_items WHERE id = ?", plan[0].ID).Scan(&status, &attempts); err != nil {
				t.Fatal(err)
			}
			if status != "pending" || attempts != 0 {
				t.Errorf("expected untouched pending item, got status=%s attempts=%d", status, attempts)
			}
		})
	}
}

func TestLinkedBatchIntakeCompletionFencesSameAttemptSessionChange(t *testing.T) {
	store := newTestStore(t)
	seedProject(t, store, "batched")
	ctx := t.Context()
	at := batchIntakeNow
	if _, err := store.EnqueueBatchIntake(ctx, batchIntakePlan("linked", 2)); err != nil {
		t.Fatal(err)
	}
	item, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, at, at.Add(time.Minute))
	if err != nil || !ok || item.SessionID != nil {
		t.Fatalf("claim: %+v ok=%v err=%v", item, ok, err)
	}
	a := seedBatchSession(t, store, "batched")
	b := seedBatchSession(t, store, "batched")
	if a.ID == b.ID {
		t.Fatal("fixture requires independent sessions")
	}
	if applied, err := store.CompleteLinkedBatchIntakeItem(ctx, item.ID, item.AttemptCount, a.ID, at); err != nil || applied {
		t.Fatalf("strict completion created an absent link: applied=%v err=%v", applied, err)
	}
	unlinked, found, err := store.GetBatchIntakeItem(ctx, item.ID)
	if err != nil || !found || !reflect.DeepEqual(unlinked, item) {
		t.Fatalf("unlinked claim changed: %+v ok=%v err=%v", unlinked, found, err)
	}
	for _, session := range []domain.SessionRecord{a, b} {
		if applied, err := store.MarkBatchIntakeItemStarted(ctx, item.ID, item.AttemptCount, session.ID, at); err != nil || !applied {
			t.Fatalf("link %s: applied=%v err=%v", session.ID, applied, err)
		}
	}
	before, found, err := store.GetBatchIntakeItem(ctx, item.ID)
	if err != nil || !found || before.SessionID == nil || *before.SessionID != b.ID {
		t.Fatalf("replacement owner: %+v ok=%v err=%v", before, found, err)
	}
	for _, stale := range []struct {
		attempt int64
		id      domain.SessionID
	}{{item.AttemptCount, a.ID}, {item.AttemptCount + 1, b.ID}, {item.AttemptCount, ""}} {
		if applied, err := store.CompleteLinkedBatchIntakeItem(ctx, item.ID, stale.attempt, stale.id, at.Add(time.Second)); err != nil || applied {
			t.Fatalf("stale completion settled replacement: %+v applied=%v err=%v", stale, applied, err)
		}
	}
	after, found, err := store.GetBatchIntakeItem(ctx, item.ID)
	if err != nil || !found || !reflect.DeepEqual(after, before) {
		t.Fatalf("stale completion changed replacement: %+v ok=%v err=%v", after, found, err)
	}
	if next, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, at, at.Add(time.Minute)); err != nil || ok || next.ID != "" {
		t.Fatalf("stale completion freed the only slot: %+v ok=%v err=%v", next, ok, err)
	}
	if applied, err := store.CompleteLinkedBatchIntakeItem(ctx, item.ID, item.AttemptCount, b.ID, at.Add(time.Second)); err != nil || !applied {
		t.Fatalf("valid exact linked settlement: applied=%v err=%v", applied, err)
	}
	if applied, err := store.CompleteLinkedBatchIntakeItem(ctx, item.ID, item.AttemptCount, b.ID, at.Add(2*time.Second)); err != nil || applied {
		t.Fatalf("duplicate completion applied: %v err=%v", applied, err)
	}
	done, found, err := store.GetBatchIntakeItem(ctx, item.ID)
	if err != nil || !found || done.Status != domain.BatchIntakeDone || done.SessionID == nil || *done.SessionID != b.ID || done.AttemptCount != item.AttemptCount {
		t.Fatalf("valid linked completion changed identity: %+v ok=%v err=%v", done, found, err)
	}
	if next, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, at.Add(2*time.Second), at.Add(time.Minute)); err != nil || !ok || next.ID != "linked-item-2" {
		t.Fatalf("confirmed settlement did not free the slot: %+v ok=%v err=%v", next, ok, err)
	}
}
