package notify

import (
	"context"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// WorkerWaitStore supplies the same current interaction facts as session
// list/get. Missing facts on a failed read must never close an inbox item.
type WorkerWaitStore interface {
	ListWaitingWorkers(context.Context) ([]domain.SessionRecord, error)
	ListPendingInteractions(context.Context, []domain.SessionID) (map[domain.SessionID][]domain.WorkerWait, error)
	ResolveWorkerWaits(context.Context, time.Time, []string) ([]domain.NotificationRecord, error)
}

// SyncWorkerWaits repairs missing inbox rows after restart, including Chat
// questions that never produce a terminal hook. It cannot answer a request.
func (m *Manager) SyncWorkerWaits(ctx context.Context, store WorkerWaitStore, delivery func(context.Context, domain.SessionRecord) ([]domain.WorkerWait, error)) (map[string]bool, error) {
	m.barrier.Lock()
	defer m.barrier.Unlock()
	workers, err := store.ListWaitingWorkers(ctx)
	if err != nil {
		return nil, err
	}
	var ids []domain.SessionID
	for _, s := range workers {
		if s.Mode == domain.SessionModeChat {
			ids = append(ids, s.ID)
		}
	}
	chat, err := store.ListPendingInteractions(ctx, ids)
	if err != nil {
		return nil, err
	}
	var incomplete error
	keys := []string{}
	current := make(map[string]bool)
	for _, s := range workers {
		waits := chat[s.ID]
		if w, ok := s.ActivityWait(); ok && len(waits) == 0 {
			waits = []domain.WorkerWait{w}
		}
		if len(waits) == 0 && delivery != nil && s.Activity.State == domain.ActivityIdle {
			waits, err = delivery(ctx, s)
			if err != nil {
				incomplete = err
				continue
			}
		}
		for _, w := range waits {
			if w.StartedAt.IsZero() {
				continue
			}
			key := w.SourceKey()
			keys = append(keys, key)
			current[key] = true
			if m.pendingInput[s.ID] != nil {
				continue
			}
			rec, err := enrich(Intent{Type: domain.NotificationNeedsInput, SessionID: s.ID, ProjectID: s.ProjectID, CreatedAt: w.StartedAt, Wait: &w})
			if err != nil {
				return nil, err
			}
			rec.ID = m.newID()
			if err := m.createLocked(ctx, rec); err != nil {
				incomplete = err
			}
		}
	}
	// Keep earlier rows until a complete pass proves them stale. Other
	// workers can still notify and wake the drain during a partial outage.
	if incomplete != nil {
		return current, incomplete
	}
	resolved, err := store.ResolveWorkerWaits(ctx, m.clock().UTC(), keys)
	if err != nil {
		return current, err
	}
	return current, m.publishResolved(ctx, resolved)
}
