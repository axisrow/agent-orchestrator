package store

import (
	"context"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// EnqueueCreatedPRClaims joins the transaction of a live Chat event, if any.
// The hook may be acknowledged only after the receipt is stored. Replays are
// idempotent and do not postpone an existing receipt.
func (s *Store) EnqueueCreatedPRClaims(ctx context.Context, id domain.SessionID, urls []string) error {
	q, ok := ctx.Value(conversationProjectionTxKey{}).(*gen.Queries)
	if !ok || q == nil {
		if err := s.writeMu.LockContext(ctx); err != nil {
			return fmt.Errorf("enqueue created PR claim: %w", err)
		}
		defer s.writeMu.Unlock()
		q = s.qw
	}
	for _, url := range urls {
		if err := q.EnqueueCreatedPRClaim(ctx, gen.EnqueueCreatedPRClaimParams{SessionID: string(id), PRURL: url}); err != nil {
			return fmt.Errorf("enqueue created PR claim: %w", err)
		}
	}
	return nil
}

// ListCreatedPRClaims returns the next batch of pending receipts in attempt order.
func (s *Store) ListCreatedPRClaims(ctx context.Context) ([]domain.CreatedPRClaim, error) {
	rows, err := s.qr.ListCreatedPRClaims(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]domain.CreatedPRClaim, 0, len(rows))
	for _, row := range rows {
		out = append(out, domain.CreatedPRClaim{SessionID: domain.SessionID(row.SessionID), URL: row.PRURL})
	}
	return out, nil
}

// TouchCreatedPRClaim records an attempt and reports whether the receipt still exists.
func (s *Store) TouchCreatedPRClaim(ctx context.Context, id domain.SessionID, url string, attemptedAt int64) (bool, error) {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return false, err
	}
	defer s.writeMu.Unlock()
	rows, err := s.qw.TouchCreatedPRClaim(ctx, gen.TouchCreatedPRClaimParams{SessionID: string(id), PRURL: url, AttemptedAt: attemptedAt})
	return rows == 1, err
}

// FinishCreatedPRClaim removes the pending receipt after ownership has been resolved.
func (s *Store) FinishCreatedPRClaim(ctx context.Context, id domain.SessionID, url string) error {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	return s.qw.FinishCreatedPRClaim(ctx, gen.FinishCreatedPRClaimParams{SessionID: string(id), PRURL: url})
}
