package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/aoagents/agent-orchestrator/backend/internal/service/scmwebhook"
)

func newWebhookFixture(t *testing.T, path string, migrate bool) (*Store, *SCMWebhookInbox) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	if migrate {
		raw, err := os.ReadFile("../migrations/20270102144000000_scm_webhook_inbox.sql")
		if err != nil {
			t.Fatal(err)
		}
		up, _, ok := strings.Cut(string(raw), "-- +goose Down")
		if !ok {
			t.Fatal("missing down migration")
		}
		if _, err = db.Exec(up); err != nil {
			t.Fatal(err)
		}
	}
	s := &Store{writeDB: db, writeMu: newContextMutex()}
	return s, NewSCMWebhookInbox(s)
}

func webhookFixtureReceipt() scmwebhook.Receipt {
	return scmwebhook.Receipt{RepositoryID: 42, DeliveryID: "9a7b424c-2aa2-4c84-989a-30f825c31e57", Event: "check_run", BodySHA256: strings.Repeat("a", 64), Numbers: []int{1, 2}, HeadSHA: strings.Repeat("b", 40)}
}

func TestSCMWebhookInboxPersistAndRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "inbox.sqlite")
	s, inbox := newWebhookFixture(t, path, true)
	r := webhookFixtureReceipt()
	if inserted, err := inbox.Persist(ctx, r); !inserted || err != nil {
		t.Fatalf("first: %v %v", inserted, err)
	}
	if err := s.writeDB.Close(); err != nil {
		t.Fatal(err)
	}
	_, restored := newWebhookFixture(t, path, false)
	if inserted, err := restored.Persist(ctx, r); inserted || err != nil {
		t.Fatalf("dedupe: %v %v", inserted, err)
	}
	for _, change := range []func(*scmwebhook.Receipt){
		func(x *scmwebhook.Receipt) { x.BodySHA256 = strings.Repeat("c", 64) },
		func(x *scmwebhook.Receipt) { x.RepositoryID++ },
		func(x *scmwebhook.Receipt) { x.Event = "check_suite" },
	} {
		x := r
		change(&x)
		if inserted, err := restored.Persist(ctx, x); inserted || !errors.Is(err, scmwebhook.ErrConflict) {
			t.Fatalf("conflict: %v %v", inserted, err)
		}
	}
	claim, ok, err := restored.Claim(ctx, time.Minute)
	if err != nil || !ok || claim.Receipt.DeliveryID != r.DeliveryID || len(claim.Receipt.Numbers) != 2 || claim.Receipt.HeadSHA != r.HeadSHA {
		t.Fatalf("recovered claim: %+v %v %v", claim, ok, err)
	}
	if _, ok, err := restored.Claim(ctx, time.Minute); ok || err != nil {
		t.Fatalf("duplicate claim: %v %v", ok, err)
	}
	if applied, err := restored.Complete(ctx, claim); !applied || err != nil {
		t.Fatalf("complete: %v %v", applied, err)
	}
	if _, ok, err := restored.Claim(ctx, time.Minute); ok || err != nil {
		t.Fatalf("replay completed: %v %v", ok, err)
	}
	if inserted, err := restored.Persist(ctx, r); inserted || err != nil {
		t.Fatalf("completed duplicate: %v %v", inserted, err)
	}
}

func TestSCMWebhookInboxExpiredClaimFencedAcrossRestart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "inbox.sqlite")
	s, inbox := newWebhookFixture(t, path, true)
	r := webhookFixtureReceipt()
	if _, err := inbox.Persist(ctx, r); err != nil {
		t.Fatal(err)
	}
	old, ok, err := inbox.Claim(ctx, time.Minute)
	if !ok || err != nil {
		t.Fatalf("claim: %v %v", ok, err)
	}
	// Synthetic clock boundary; do not rely on sleeps or a live daemon.
	if _, err = s.writeDB.Exec(`UPDATE scm_webhook_inbox SET lease_expires_at_ns=? WHERE delivery_id=?`, int64(1), r.DeliveryID); err != nil {
		t.Fatal(err)
	}
	if applied, err := inbox.Complete(ctx, old); applied || err != nil {
		t.Fatalf("expired: %v %v", applied, err)
	}
	if err = s.writeDB.Close(); err != nil {
		t.Fatal(err)
	}
	_, restored := newWebhookFixture(t, path, false)
	next, ok, err := restored.Claim(ctx, time.Minute)
	if !ok || err != nil || next.Token == old.Token {
		t.Fatalf("replacement: %+v %v %v", next, ok, err)
	}
	if applied, err := restored.Complete(ctx, old); applied || err != nil {
		t.Fatalf("stale: %v %v", applied, err)
	}
	if applied, err := restored.Complete(ctx, next); !applied || err != nil {
		t.Fatalf("current: %v %v", applied, err)
	}
	if applied, err := restored.Complete(ctx, next); applied || err != nil {
		t.Fatalf("repeat completion: %v %v", applied, err)
	}
}

func TestSCMWebhookInboxConcurrentDuplicateAndFailure(t *testing.T) {
	ctx := context.Background()
	s, inbox := newWebhookFixture(t, filepath.Join(t.TempDir(), "inbox.sqlite"), true)
	r := webhookFixtureReceipt()
	if _, err := s.writeDB.Exec(`CREATE TRIGGER reject_receipt BEFORE INSERT ON scm_webhook_inbox BEGIN SELECT RAISE(ABORT,'fixture refusal'); END`); err != nil {
		t.Fatal(err)
	}
	if inserted, err := inbox.Persist(ctx, r); inserted || err == nil {
		t.Fatalf("refused insert: %v %v", inserted, err)
	}
	var count int
	if err := s.writeDB.QueryRow(`SELECT count(*) FROM scm_webhook_inbox`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("failed insert persisted: %d %v", count, err)
	}
	if _, err := s.writeDB.Exec(`DROP TRIGGER reject_receipt`); err != nil {
		t.Fatal(err)
	}
	const n = 8
	results := make(chan bool, n)
	var wg sync.WaitGroup
	for j := 0; j < n; j++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			inserted, err := inbox.Persist(ctx, r)
			if err != nil {
				t.Errorf("concurrent persist: %v", err)
			}
			results <- inserted
		}()
	}
	wg.Wait()
	close(results)
	count = 0
	for inserted := range results {
		if inserted {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("inserted %d times", count)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if inserted, err := inbox.Persist(cancelled, r); inserted || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v %v", inserted, err)
	}
	ambient := context.WithValue(ctx, conversationProjectionTxKey{}, "fixture")
	if inserted, err := inbox.Persist(ambient, r); inserted || !errors.Is(err, scmwebhook.ErrInvalid) {
		t.Fatalf("ambient precommit ACK: %v %v", inserted, err)
	}
}
