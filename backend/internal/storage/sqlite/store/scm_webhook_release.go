package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/service/scmwebhook"
)

var _ scmwebhook.ClaimStore = (*SCMWebhookInbox)(nil)

// Release returns a current unexpired claim to pending only when no refresh
// began (for example cancellation before handler entry). The caller must stop
// the current pass. Failed or uncertain refreshes retain their lease instead.
func (i *SCMWebhookInbox) Release(ctx context.Context, claim SCMWebhookClaim) (bool, error) {
	if claim.Token == "" || claim.Receipt.DeliveryID == "" {
		return false, scmwebhook.ErrInvalid
	}
	var applied bool
	err := i.transaction(ctx, func(tx *sql.Tx) error {
		now := time.Now().UnixNano()
		result, err := tx.ExecContext(ctx, `UPDATE scm_webhook_inbox SET state='pending',claim_token=NULL,lease_expires_at_ns=NULL
			WHERE source=? AND delivery_id=? AND state='claimed' AND claim_token=? AND lease_expires_at_ns>?`,
			webhookSource, claim.Receipt.DeliveryID, claim.Token, now)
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
