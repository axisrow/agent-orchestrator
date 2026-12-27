package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// LoadReviewBot returns saved scheduler state for the requested installation scope.
func (s *Store) LoadReviewBot(ctx context.Context, key string) ([]byte, error) {
	raw, err := s.qr.LoadReviewBotState(ctx, key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return []byte(raw), err
}

// SaveReviewBot commits event cursors and native run transitions together.
// The single daemon instance serializes the bot's state machine. Existing
// standalone URL requests share the same unique PR/head/base constraint.
func (s *Store) SaveReviewBot(ctx context.Context, key string, raw []byte, jobs []domain.StandaloneReview) error {
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	return s.inTx(ctx, "review bot checkpoint", func(q *gen.Queries) error {
		for _, j := range jobs {
			if j.BotScope != key || j.Run.SessionID != "" || j.Run.AutoInjectReview {
				return errors.New("invalid independent review identity")
			}
			// Reuse the standalone private attempt envelope. Launch and handle
			// must survive daemon restart but never appear in the HTTP DTO.
			data, err := json.Marshal(savedStandaloneReview{StandaloneReview: j, Attempt: j.LaunchID, Handle: j.HandleID})
			if err != nil {
				return err
			}
			if err := q.SaveStandaloneReview(ctx, gen.SaveStandaloneReviewParams{ID: j.Run.ID, PRURL: j.Run.PRURL, HeadSha: j.Run.TargetSHA, BaseSha: j.BaseSHA, Payload: string(data)}); err != nil {
				return err
			}
		}
		return q.SaveReviewBotState(ctx, gen.SaveReviewBotStateParams{Scope: key, Payload: string(raw)})
	})
}
