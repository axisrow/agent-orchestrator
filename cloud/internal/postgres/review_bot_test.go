package postgres

import (
	"context"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

func TestReviewBotInboxReplayRevocationAndPostBudget(t *testing.T) {
	url := os.Getenv("AO_CLOUD_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set AO_CLOUD_TEST_DATABASE_URL to an isolated PostgreSQL test database")
	}
	ctx := t.Context()
	if err := Migrate(ctx, url); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	key := uuid.NewString()
	defer func() {
		for _, table := range []string{"ao_review_bot_inbox", "ao_review_bot_revoked", "ao_review_bot_attempt"} {
			_, _ = s.pool.Exec(context.Background(), "DELETE FROM "+table+" WHERE scope=$1", key)
		}
	}()
	e := bot.Event{Action: "command", Number: 12, Command: bot.Review, Delivery: "one", Digest: "abc"}
	for _, delivery := range []string{"one", "one", "two"} {
		e.Delivery = delivery
		if err = s.PutReviewEvent(ctx, key, e); err != nil {
			t.Fatal(err)
		}
	}
	e.Delivery = "one"
	e.Digest = "def"
	if err = s.PutReviewEvent(ctx, key, e); !errors.Is(err, bot.ErrDenied) {
		t.Fatal("delivery collision", err)
	}
	for range 2 {
		event, err := s.NextReviewEvent(ctx, key)
		if err != nil || event == nil || event.Command != bot.Review || event.Delivery != "one" {
			t.Fatal(event, err)
		}
	}
	if err = s.AckReviewEvent(ctx, key, "one"); err != nil {
		t.Fatal(err)
	}
	if event, err := s.NextReviewEvent(ctx, key); err != nil || event != nil {
		t.Fatal("replay", event, err)
	}
	var success atomic.Int32
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			if s.ReserveReview(ctx, key, "rev", "run", "hash") == nil {
				success.Add(1)
			}
		})
	}
	wg.Wait()
	if success.Load() != 1 {
		t.Fatal("reservation race", success.Load())
	}
	if s.ReserveReview(ctx, key, "rev", "run", "hash") == nil {
		t.Fatal("early retry")
	}
	if _, err = s.pool.Exec(ctx, "UPDATE ao_review_bot_attempt SET attempted_at=now()-interval '31 seconds' WHERE scope=$1", key); err != nil {
		t.Fatal(err)
	}
	if s.ReserveReview(ctx, key, "rev", "run", "changed") == nil {
		t.Fatal("mutated retry")
	}
	if s.ReserveReview(ctx, key, "rev", "run", "hash") == nil || s.ReserveReview(ctx, key, "rev", "new-run", "hash") == nil {
		t.Fatal("a lost response must never grant a second POST, even after the delay or a restart")
	}
	if err = s.ReserveReview(ctx, key, "next-rev", "new-run", "hash"); err != nil {
		t.Fatal(err)
	}
	if err = s.PutReviewEvent(ctx, key, bot.Event{Action: "revoke"}); err != nil {
		t.Fatal(err)
	}
	if revoked, err := s.ReviewRevoked(ctx, key); err != nil || !revoked {
		t.Fatal(revoked, err)
	}
}
