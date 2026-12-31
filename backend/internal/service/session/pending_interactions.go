package session

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// awaitingUserLister is the read-only batch query behind the status overlay.
// A store failure retains the recorded status rather than inventing a wait.
// Ported from upstream #13537 (4757f88b), adapted to fork's read model.
type awaitingUserLister interface {
	ListSessionsAwaitingUser(context.Context, []domain.SessionID) (map[domain.SessionID]bool, error)
}

func canAwaitUser(rec domain.SessionRecord) bool {
	return !rec.IsTerminated && domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeChat &&
		(rec.Activity.State == domain.ActivityActive || rec.Activity.State == domain.ActivityIdle)
}

func (s *Service) sessionsAwaitingUser(ctx context.Context, records []domain.SessionRecord) map[domain.SessionID]bool {
	lister, ok := s.store.(awaitingUserLister)
	if !ok {
		return nil
	}
	var ids []domain.SessionID
	for _, rec := range records {
		if canAwaitUser(rec) {
			ids = append(ids, rec.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	waiting, err := lister.ListSessionsAwaitingUser(ctx, ids)
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("list sessions awaiting the user", "err", err)
		}
		return nil
	}
	return waiting
}
