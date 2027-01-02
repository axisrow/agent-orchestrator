package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// The current conversation is the one SelectConversationBySession chooses.
// An inactive branch or rolled-back turn cannot keep a session waiting.
// Ported from upstream #13537 (4757f88b), with the fork's active-branch guard.
const sessionsAwaitingUserSQL = `
SELECT CAST(wanted.value AS TEXT), a.id, a.kind, a.created_at FROM json_each(?) AS wanted
  JOIN conversations c
  JOIN conversation_activities a ON a.conversation_id = c.id
  WHERE c.id = (
      SELECT selected.id FROM conversations selected
      WHERE selected.current_session_id = wanted.value
      ORDER BY selected.scope = 'project' DESC, selected.created_at DESC, selected.id DESC LIMIT 1)
    AND a.branch_id = c.active_branch_id
    AND a.kind IN ('approval', 'user_input') AND a.status = 'pending'
    AND NOT EXISTS (SELECT 1 FROM conversation_turns t WHERE t.id = a.turn_id AND t.rolled_back_at IS NOT NULL)
 ORDER BY a.sequence DESC`

// ListSessionsAwaitingUser returns sessions whose current chat awaits the user.
func (s *Store) ListSessionsAwaitingUser(ctx context.Context, ids []domain.SessionID) (map[domain.SessionID]bool, error) {
	waits, err := s.ListPendingInteractions(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[domain.SessionID]bool, len(waits))
	for id := range waits {
		out[id] = true
	}
	return out, nil
}

// ListPendingInteractions returns each current request without reading its payload.
func (s *Store) ListPendingInteractions(ctx context.Context, ids []domain.SessionID) (map[domain.SessionID][]domain.WorkerWait, error) {
	out := make(map[domain.SessionID][]domain.WorkerWait)
	if len(ids) == 0 {
		return out, nil
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, fmt.Errorf("marshal session ids: %w", err)
	}
	rows, err := s.readDB.QueryContext(ctx, sessionsAwaitingUserSQL, string(encoded))
	if err != nil {
		return nil, fmt.Errorf("list sessions awaiting the user: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id domain.SessionID
		var operation string
		var kind domain.ActivityKind
		var at time.Time
		if err := rows.Scan(&id, &operation, &kind, &at); err != nil {
			return nil, fmt.Errorf("list sessions awaiting the user: %w", err)
		}
		reason := domain.SessionWaitQuestion
		if kind == domain.ActivityKindApproval {
			reason = domain.SessionWaitApproval
		}
		out[id] = append(out[id], domain.NewWorkerWait(id, reason, at, operation))
	}
	return out, rows.Err()
}

// ListWaitingWorkers restricts restart repair to live worker candidates.
// The active branch and rollback fences are applied by ListPendingInteractions.
func (s *Store) ListWaitingWorkers(ctx context.Context) ([]domain.SessionRecord, error) {
	rows, err := s.readDB.QueryContext(ctx, `SELECT id FROM sessions
 WHERE kind='worker' AND is_terminated=0 AND hibernated_at IS NULL
 AND (activity_state IN ('blocked','waiting_input') OR
 (activity_state='idle' AND EXISTS (SELECT 1 FROM pr WHERE pr.session_id=sessions.id AND pr.pr_state IN ('open','draft'))) OR
 (session_mode='chat' AND activity_state IN ('active','idle') AND id IN (
 SELECT c.current_session_id FROM conversations c JOIN conversation_activities a ON c.id=a.conversation_id
 WHERE a.status='pending' AND a.kind IN ('approval','user_input'))))`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []domain.SessionID
	for rows.Next() {
		var id domain.SessionID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var workers []domain.SessionRecord
	for _, id := range ids {
		rec, ok, err := s.GetSession(ctx, id)
		if err != nil {
			return nil, err
		}
		if ok && !rec.IsTerminated && rec.HibernatedAt == nil && rec.Activity.State != domain.ActivityExited {
			workers = append(workers, rec)
		}
	}
	return workers, nil
}

// ResolveWorkerWaits closes individual requests, not every request in a session.
func (s *Store) ResolveWorkerWaits(ctx context.Context, at time.Time, keys []string) ([]domain.NotificationRecord, error) {
	encoded, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.qw.ResolveWorkerWaits(ctx, gen.ResolveWorkerWaitsParams{ResolvedAt: timeToNullTime(at), CurrentKeys: string(encoded)})
	if err != nil {
		return nil, err
	}
	var visible []domain.NotificationRecord
	for _, row := range rows {
		if !row.DismissedAt.Valid {
			visible = append(visible, notificationFromGen(row))
		}
	}
	return visible, nil
}
