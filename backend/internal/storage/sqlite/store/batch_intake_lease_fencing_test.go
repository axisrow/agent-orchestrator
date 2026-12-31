package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// Slice F1 fail-closed contract for the #689 MVP wiring: an expired lease is
// never re-issued by the FIFO claim — the row stays claimed durably until an
// explicitly attempt-bound release confirms no effect; only then is it
// retried as the next attempt, and a stale or repeated release is a no-op.
func TestBatchIntakeLeaseFencingHoldsUntilExplicitRelease(t *testing.T) {
	store := newTestStore(t)
	seedProject(t, store, "batched")
	ctx := context.Background()
	if _, err := store.EnqueueBatchIntake(ctx, batchIntakePlan("fence-1", 1)); err != nil {
		t.Fatalf("EnqueueBatchIntake: %v", err)
	}

	held, ok, err := store.ClaimNextBatchIntakeItem(ctx, batchIntakeNow, batchIntakeNow.Add(30*time.Second))
	if err != nil || !ok || held.AttemptCount != 1 {
		t.Fatalf("claim: ok=%v attempt=%d err=%v", ok, held.AttemptCount, err)
	}
	at := batchIntakeNow.Add(3 * time.Minute)
	heldAgain, ok, err := store.ClaimNextBatchIntakeItem(ctx, at, at.Add(time.Minute))
	if err != nil || ok || heldAgain.ID != "" {
		t.Fatalf("an expired lease was re-issued without an explicit release: %+v ok=%v err=%v", heldAgain, ok, err)
	}
	heldRow, ok, err := store.GetBatchIntakeItem(ctx, held.ID)
	if err != nil || !ok || heldRow.Status != domain.BatchIntakeClaimed || heldRow.AttemptCount != 1 {
		t.Fatalf("expired lease must stay claimed durably: %#v ok=%v err=%v", heldRow, ok, err)
	}
	for _, wrong := range []int64{0, 2} {
		if released, err := store.ReleaseBatchIntakeItem(ctx, held.ID, wrong, "wrong attempt", at); err != nil || released {
			t.Fatalf("wrong attempt %d released: %v err=%v", wrong, released, err)
		}
	}
	heldRow, ok, err = store.GetBatchIntakeItem(ctx, held.ID)
	if err != nil || !ok || heldRow.Status != domain.BatchIntakeClaimed {
		t.Fatalf("wrong attempt changed the held row: %#v ok=%v err=%v", heldRow, ok, err)
	}
	if released, err := store.ReleaseBatchIntakeItem(ctx, held.ID, held.AttemptCount, "confirmed no effect", at); err != nil || !released {
		t.Fatalf("explicit no-effect release: %v err=%v", released, err)
	}
	if again, err := store.ReleaseBatchIntakeItem(ctx, held.ID, held.AttemptCount, "repeat", at); err != nil || again {
		t.Fatalf("a repeated release settled twice: %v err=%v", again, err)
	}
	pending, ok, err := store.GetBatchIntakeItem(ctx, held.ID)
	if err != nil || !ok || pending.Status != domain.BatchIntakePending || pending.ErrorMessage != "confirmed no effect" {
		t.Fatalf("released row = %#v ok=%v err=%v", pending, ok, err)
	}
	retry, ok, err := store.ClaimNextBatchIntakeItem(ctx, at, at.Add(time.Hour))
	if err != nil || !ok || retry.ID != held.ID || retry.AttemptCount != 2 {
		t.Fatalf("retry claim: ok=%v id=%s attempt=%d err=%v", ok, retry.ID, retry.AttemptCount, err)
	}
	session := seedBatchSession(t, store, "batched")
	if applied, err := store.CompleteBatchIntakeItem(ctx, retry.ID, retry.AttemptCount, session.ID, at); err != nil || !applied {
		t.Fatalf("retry settle: applied=%v err=%v", applied, err)
	}
	stale, ok, err := store.GetBatchIntakeItem(ctx, held.ID)
	if err != nil || !ok || stale.Status != domain.BatchIntakeDone || stale.AttemptCount != 2 {
		t.Fatalf("settled retry = %#v ok=%v err=%v", stale, ok, err)
	}
}
