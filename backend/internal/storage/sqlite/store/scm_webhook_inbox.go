package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/service/scmwebhook"
)

const webhookSource = "github"

// SCMWebhookInbox uses the same daemon SQLite writer and lock as the existing
// durable batch intake. It stores only normalized refresh hints, not raw
// request payloads or credentials. Nothing calls it automatically yet.
type SCMWebhookInbox struct{ store *Store }

// NewSCMWebhookInbox returns the inert storage adapter for a verified ingress.
func NewSCMWebhookInbox(s *Store) *SCMWebhookInbox { return &SCMWebhookInbox{store: s} }

var _ scmwebhook.Inbox = (*SCMWebhookInbox)(nil)

func (i *SCMWebhookInbox) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	// Ambient projection transactions cannot ACK before their outer commit.
	// Refuse rather than borrow one or attempt its non-reentrant writer lock.
	if i == nil || i.store == nil || ctx.Value(conversationProjectionTxKey{}) != nil {
		return scmwebhook.ErrInvalid
	}
	s := i.store
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	tx, err := s.writeDB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// Persist inserts the receipt, or recognizes an exact earlier receipt, in one
// writer transaction. The bool is meaningful only on successful commit. A
// repeated delivery ID with changed body, event or repo is never acknowledged.
func (i *SCMWebhookInbox) Persist(ctx context.Context, r scmwebhook.Receipt) (bool, error) {
	if r.RepositoryID <= 0 || len(r.DeliveryID) != 36 || r.DeliveryID != strings.ToLower(r.DeliveryID) || len(r.BodySHA256) != 64 || r.Event == "" {
		return false, scmwebhook.ErrInvalid
	}
	numbers, err := json.Marshal(r.Numbers)
	if err != nil {
		return false, err
	}
	var inserted bool
	err = i.transaction(ctx, func(tx *sql.Tx) error {
		result, err := tx.ExecContext(ctx, `INSERT INTO scm_webhook_inbox
			(source,delivery_id,repository_id,event,body_sha256,numbers_json,head_sha,ref,state,received_at_ns)
			VALUES (?,?,?,?,?,?,?,?,'pending',?) ON CONFLICT(source,delivery_id) DO NOTHING`,
			webhookSource, r.DeliveryID, r.RepositoryID, r.Event, r.BodySHA256, string(numbers), r.HeadSHA, r.Ref, time.Now().UnixNano())
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count == 1 {
			inserted = true
			return nil
		}
		var repo int64
		var event, digest string
		err = tx.QueryRowContext(ctx, `SELECT repository_id,event,body_sha256 FROM scm_webhook_inbox WHERE source=? AND delivery_id=?`, webhookSource, r.DeliveryID).Scan(&repo, &event, &digest)
		if err != nil {
			return err
		}
		if repo != r.RepositoryID || event != r.Event || digest != r.BodySHA256 {
			return scmwebhook.ErrConflict
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return inserted, nil
}

// SCMWebhookClaim identifies one delivery attempt. Its random token is a
// storage fencing token, not a credential and not merge authority.
type SCMWebhookClaim struct {
	Receipt        scmwebhook.Receipt
	Token          string
	LeaseExpiresAt time.Time
}

// Claim returns at most one pending or expired receipt. Callers must invoke
// it only on an explicit event/wake or bounded startup recovery; this method
// installs no timer or scheduler. A new token fences the previous attempt.
func (i *SCMWebhookInbox) Claim(ctx context.Context, lease time.Duration) (SCMWebhookClaim, bool, error) {
	if lease <= 0 || lease > time.Hour {
		return SCMWebhookClaim{}, false, scmwebhook.ErrInvalid
	}
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return SCMWebhookClaim{}, false, err
	}
	token := hex.EncodeToString(raw[:])
	var claim SCMWebhookClaim
	var found bool
	err := i.transaction(ctx, func(tx *sql.Tx) error {
		now := time.Now()
		expires := now.Add(lease)
		var numbers string
		r := &claim.Receipt
		err := tx.QueryRowContext(ctx, `SELECT delivery_id,repository_id,event,body_sha256,numbers_json,head_sha,ref
			FROM scm_webhook_inbox WHERE source=? AND (state='pending' OR (state='claimed' AND lease_expires_at_ns<=?))
			ORDER BY received_at_ns,delivery_id LIMIT 1`, webhookSource, now.UnixNano()).Scan(&r.DeliveryID, &r.RepositoryID, &r.Event, &r.BodySHA256, &numbers, &r.HeadSHA, &r.Ref)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal([]byte(numbers), &r.Numbers); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, `UPDATE scm_webhook_inbox SET state='claimed',claim_token=?,lease_expires_at_ns=?
			WHERE source=? AND delivery_id=? AND (state='pending' OR (state='claimed' AND lease_expires_at_ns<=?))`,
			token, expires.UnixNano(), webhookSource, r.DeliveryID, now.UnixNano())
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return errors.New("webhook inbox claim changed")
		}
		claim.Token = token
		claim.LeaseExpiresAt = expires
		found = true
		return nil
	})
	if err != nil || !found {
		return SCMWebhookClaim{}, false, err
	}
	return claim, true, nil
}

// Complete records processing only for the current unexpired claim. Processing
// means handled as a refresh hint; it never asserts a review, QA or merge pass.
// If processing failed, leave the claim for explicit bounded recovery after
// expiry rather than silently marking it complete or initiating a retry loop.
func (i *SCMWebhookInbox) Complete(ctx context.Context, claim SCMWebhookClaim) (bool, error) {
	if claim.Token == "" || claim.Receipt.DeliveryID == "" {
		return false, scmwebhook.ErrInvalid
	}
	var applied bool
	err := i.transaction(ctx, func(tx *sql.Tx) error {
		now := time.Now().UnixNano()
		result, err := tx.ExecContext(ctx, `UPDATE scm_webhook_inbox SET state='processed',claim_token=NULL,lease_expires_at_ns=NULL,processed_at_ns=?
			WHERE source=? AND delivery_id=? AND state='claimed' AND claim_token=? AND lease_expires_at_ns>?`,
			now, webhookSource, claim.Receipt.DeliveryID, claim.Token, now)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		applied = count == 1
		return nil
	})
	if err != nil {
		return false, err
	}
	return applied, nil
}
