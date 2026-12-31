package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// The current conversation is the one SelectConversationBySession chooses.
// An inactive branch or rolled-back turn cannot keep a session waiting.
// Ported from upstream #13537 (4757f88b), with the fork's active-branch guard.
const sessionsAwaitingUserSQL = `
SELECT CAST(wanted.value AS TEXT) FROM json_each(?) AS wanted
WHERE EXISTS (
  SELECT 1 FROM conversations c
  JOIN conversation_activities a ON a.conversation_id = c.id
  WHERE c.id = (
      SELECT selected.id FROM conversations selected
      WHERE selected.current_session_id = wanted.value
      ORDER BY selected.scope = 'project' DESC, selected.created_at DESC, selected.id DESC LIMIT 1)
    AND a.branch_id = c.active_branch_id
    AND a.kind IN ('approval', 'user_input') AND a.status = 'pending'
    AND NOT EXISTS (SELECT 1 FROM conversation_turns t WHERE t.id = a.turn_id AND t.rolled_back_at IS NOT NULL))`

// ListSessionsAwaitingUser returns sessions whose current chat awaits the user.
func (s *Store) ListSessionsAwaitingUser(ctx context.Context, ids []domain.SessionID) (map[domain.SessionID]bool, error) {
	out := make(map[domain.SessionID]bool)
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
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("list sessions awaiting the user: %w", err)
		}
		out[domain.SessionID(id)] = true
	}
	return out, rows.Err()
}
