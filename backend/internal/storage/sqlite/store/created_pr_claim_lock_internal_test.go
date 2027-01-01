package store

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestCreatedPRReceiptEnqueueHonorsWriterDeadline(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE created_pr_claims (session_id TEXT NOT NULL, pr_url TEXT NOT NULL, attempted_at INTEGER NOT NULL DEFAULT 0, PRIMARY KEY (session_id, pr_url))`); err != nil {
		t.Fatal(err)
	}
	st := NewStore(db, db)
	st.writeMu.Lock()
	locked := true
	defer func() {
		if locked {
			st.writeMu.Unlock()
		}
	}()

	const url = "https://github.com/o/r/pull/42"
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() { result <- st.EnqueueCreatedPRClaims(ctx, "ao-1", []string{url}) }()
	select {
	case err := <-result:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("enqueue error = %v, want deadline exceeded", err)
		}
	case <-time.After(time.Second):
		t.Fatal("enqueue still waiting after its deadline while another writer holds the lock")
	}
	if claims, err := st.ListCreatedPRClaims(context.Background()); err != nil || len(claims) != 0 {
		t.Fatalf("timed-out enqueue left receipts: %v, err=%v", claims, err)
	}
	st.writeMu.Unlock()
	locked = false
	if err := st.EnqueueCreatedPRClaims(context.Background(), "ao-1", []string{url}); err != nil {
		t.Fatal(err)
	}
	if claims, err := st.ListCreatedPRClaims(context.Background()); err != nil || len(claims) != 1 || claims[0].URL != url {
		t.Fatalf("retry after unlock: receipts=%v, err=%v", claims, err)
	}
}
