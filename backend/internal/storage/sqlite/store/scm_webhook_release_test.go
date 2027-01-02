package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestSCMWebhookReleaseFencesExactUnexpiredClaim(t *testing.T) {
	ctx := t.Context()
	s, inbox := newWebhookFixture(t, filepath.Join(t.TempDir(), "inbox.sqlite"), true)
	receipt := webhookFixtureReceipt()
	if _, err := inbox.Persist(ctx, receipt); err != nil {
		t.Fatal(err)
	}
	first, ok, err := inbox.Claim(ctx, time.Minute)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	wrong := first
	wrong.Token = "foreign"
	if applied, err := inbox.Release(ctx, wrong); applied || err != nil {
		t.Fatalf("foreign: %v %v", applied, err)
	}
	if applied, err := inbox.Release(ctx, first); !applied || err != nil {
		t.Fatalf("release: %v %v", applied, err)
	}
	second, ok, err := inbox.Claim(ctx, time.Minute)
	if err != nil || !ok || second.Token == first.Token {
		t.Fatalf("new claim: %v %v", ok, err)
	}
	if applied, err := inbox.Release(ctx, first); applied || err != nil {
		t.Fatalf("stale release: %v %v", applied, err)
	}
	if applied, err := inbox.Complete(ctx, first); applied || err != nil {
		t.Fatalf("stale complete: %v %v", applied, err)
	}
	if _, err := s.writeDB.Exec(`UPDATE scm_webhook_inbox SET lease_expires_at_ns=? WHERE delivery_id=?`, int64(1), receipt.DeliveryID); err != nil {
		t.Fatal(err)
	}
	if applied, err := inbox.Release(ctx, second); applied || err != nil {
		t.Fatalf("expired release: %v %v", applied, err)
	}
	third, ok, err := inbox.Claim(ctx, time.Minute)
	if err != nil || !ok || third.Token == second.Token {
		t.Fatalf("expired recovery: %v %v", ok, err)
	}
	if applied, err := inbox.Complete(ctx, third); !applied || err != nil {
		t.Fatalf("complete: %v %v", applied, err)
	}
	if applied, err := inbox.Release(ctx, third); applied || err != nil {
		t.Fatalf("processed release: %v %v", applied, err)
	}
}
