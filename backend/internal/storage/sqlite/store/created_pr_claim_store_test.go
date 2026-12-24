package store_test

import (
	"context"
	"errors"
	"testing"
)

// The completed live tool event and the creation receipt share a transaction.
// If the projection aborts, neither the event nor the receipt is acknowledged.
func TestCreatedPRReceiptSharesProjectionTransaction(t *testing.T) {
	ctx := context.Background()
	st, _, session, conv := archiveBranchFixture(t)
	const url = "https://github.com/o/r/pull/42"
	fail := errors.New("projection failed after enqueue")
	_, err := st.ProjectProviderEvent(ctx, conv.ID, session.ID, "generation-root", "pr-created", "activity.completed", `{}`, testNow, func(txCtx context.Context) error {
		if err := st.EnqueueCreatedPRClaims(txCtx, session.ID, []string{url}); err != nil {
			return err
		}
		return fail
	})
	if !errors.Is(err, fail) {
		t.Fatalf("expected rollback: %v", err)
	}
	if got, err := st.ListCreatedPRClaims(ctx); err != nil || len(got) != 0 {
		t.Fatalf("rolled-back receipts=%v err=%v", got, err)
	}
	for i := 0; i < 2; i++ {
		if _, err := st.ProjectProviderEvent(ctx, conv.ID, session.ID, "generation-root", "pr-created", "activity.completed", `{}`, testNow, func(txCtx context.Context) error {
			return st.EnqueueCreatedPRClaims(txCtx, session.ID, []string{url, url})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := st.ListCreatedPRClaims(ctx); err != nil || len(got) != 1 || got[0].URL != url {
		t.Fatalf("committed receipts=%v err=%v", got, err)
	}
}
