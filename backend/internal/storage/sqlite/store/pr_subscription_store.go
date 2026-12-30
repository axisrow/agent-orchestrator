package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// CreatePRSubscription stores a new active watch, returning
// ErrPRSubscriptionLimitReached when the session already holds
// domain.MaxActivePRSubscriptions active watches.
func (s *Store) CreatePRSubscription(ctx context.Context, sub domain.PRSubscription) (domain.PRSubscription, error) {
	events, err := json.Marshal(sub.Events)
	if err != nil {
		return domain.PRSubscription{}, fmt.Errorf("marshal subscription events: %w", err)
	}
	baseline, err := json.Marshal(sub.Baseline)
	if err != nil {
		return domain.PRSubscription{}, fmt.Errorf("marshal subscription baseline: %w", err)
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	active, err := s.qr.ListActivePRSubscriptionsBySession(ctx, sub.SessionID)
	if err != nil {
		return domain.PRSubscription{}, fmt.Errorf("count active subscriptions: %w", err)
	}
	if len(active) >= domain.MaxActivePRSubscriptions {
		return domain.PRSubscription{}, domain.ErrPRSubscriptionLimitReached
	}
	row, err := s.qw.CreatePRSubscription(ctx, gen.CreatePRSubscriptionParams{
		ID:           sub.ID,
		SessionID:    sub.SessionID,
		PRURL:        sub.PRURL,
		PRNumber:     int64(sub.PRNumber),
		EventsJson:   string(events),
		Note:         sub.Note,
		HeadSha:      sub.HeadSHA,
		BaselineJson: string(baseline),
		CreatedAt:    sub.CreatedAt,
	})
	if err != nil {
		return domain.PRSubscription{}, fmt.Errorf("create pr subscription: %w", err)
	}
	return prSubscriptionFromRow(row), nil
}

// GetPRSubscription reads one watch by id; ok=false when it does not exist.
func (s *Store) GetPRSubscription(ctx context.Context, id string) (domain.PRSubscription, bool, error) {
	row, err := s.qr.GetPRSubscription(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.PRSubscription{}, false, nil
	}
	if err != nil {
		return domain.PRSubscription{}, false, fmt.Errorf("get pr subscription: %w", err)
	}
	return prSubscriptionFromRow(row), true, nil
}

// ListPRSubscriptionsBySession returns every watch the session holds, closed
// ones included, newest first.
func (s *Store) ListPRSubscriptionsBySession(ctx context.Context, sessionID domain.SessionID) ([]domain.PRSubscription, error) {
	rows, err := s.qr.ListPRSubscriptionsBySession(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list pr subscriptions: %w", err)
	}
	out := make([]domain.PRSubscription, 0, len(rows))
	for _, row := range rows {
		out = append(out, prSubscriptionFromRow(row))
	}
	return out, nil
}

// ListActivePRSubscriptionsBySession returns the session's watches that are
// still open, newest first.
func (s *Store) ListActivePRSubscriptionsBySession(ctx context.Context, sessionID domain.SessionID) ([]domain.PRSubscription, error) {
	rows, err := s.qr.ListActivePRSubscriptionsBySession(ctx, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list active pr subscriptions: %w", err)
	}
	out := make([]domain.PRSubscription, 0, len(rows))
	for _, row := range rows {
		out = append(out, prSubscriptionFromRow(row))
	}
	return out, nil
}

// ListActivePRSubscriptionsByPR returns the watches any session holds on one
// PR, oldest first, so evaluation reaches them in creation order.
func (s *Store) ListActivePRSubscriptionsByPR(ctx context.Context, prURL string) ([]domain.PRSubscription, error) {
	rows, err := s.qr.ListActivePRSubscriptionsByPR(ctx, prURL)
	if err != nil {
		return nil, fmt.Errorf("list active pr subscriptions by pr: %w", err)
	}
	out := make([]domain.PRSubscription, 0, len(rows))
	for _, row := range rows {
		out = append(out, prSubscriptionFromRow(row))
	}
	return out, nil
}

// ListActivePRSubscriptions returns every active watch. The session-list read
// uses it once per page instead of a query per session.
func (s *Store) ListActivePRSubscriptions(ctx context.Context) ([]domain.PRSubscription, error) {
	rows, err := s.qr.ListActivePRSubscriptions(ctx)
	if err != nil {
		return nil, fmt.Errorf("list active pr subscriptions: %w", err)
	}
	out := make([]domain.PRSubscription, 0, len(rows))
	for _, row := range rows {
		out = append(out, prSubscriptionFromRow(row))
	}
	return out, nil
}

// UpdatePRSubscriptionBaseline persists the watch's durable evaluation
// bookkeeping, leaving the watch open.
func (s *Store) UpdatePRSubscriptionBaseline(ctx context.Context, id string, baseline domain.PRSubscriptionBaseline) error {
	data, err := json.Marshal(baseline)
	if err != nil {
		return fmt.Errorf("marshal subscription baseline: %w", err)
	}
	if err := s.qw.UpdatePRSubscriptionBaseline(ctx, gen.UpdatePRSubscriptionBaselineParams{BaselineJson: string(data), ID: id}); err != nil {
		return fmt.Errorf("update pr subscription baseline: %w", err)
	}
	return nil
}

// ClosePRSubscription moves an active watch to fired or canceled, recording
// what it concluded. rows=0 means the watch was already closed by a concurrent
// path, which callers treat as losing the fire.
func (s *Store) ClosePRSubscription(ctx context.Context, id string, status domain.PRSubscriptionStatus, firedEvent domain.PRSubscriptionEvent, firedSummary string, at time.Time) (bool, error) {
	if status == domain.PRSubscriptionActive {
		return false, fmt.Errorf("close pr subscription: cannot close to active")
	}
	rows, err := s.qw.ClosePRSubscription(ctx, gen.ClosePRSubscriptionParams{
		Status:       status,
		FiredEvent:   firedEvent,
		FiredSummary: firedSummary,
		ClosedAt:     sql.NullTime{Time: at.UTC(), Valid: true},
		ID:           id,
	})
	if err != nil {
		return false, fmt.Errorf("close pr subscription: %w", err)
	}
	return rows > 0, nil
}

func prSubscriptionFromRow(row gen.PRSubscription) domain.PRSubscription {
	sub := domain.PRSubscription{
		ID:           row.ID,
		SessionID:    row.SessionID,
		PRURL:        row.PRURL,
		PRNumber:     int(row.PRNumber),
		Note:         row.Note,
		HeadSHA:      row.HeadSha,
		Status:       row.Status,
		FiredEvent:   row.FiredEvent,
		FiredSummary: row.FiredSummary,
		CreatedAt:    row.CreatedAt,
	}
	if err := json.Unmarshal([]byte(row.EventsJson), &sub.Events); err != nil {
		// A malformed events list leaves the watch with no events; Validate
		// refuses it and evaluation skips it rather than guessing.
		sub.Events = nil
	}
	_ = json.Unmarshal([]byte(row.BaselineJson), &sub.Baseline)
	if row.ClosedAt.Valid {
		sub.ClosedAt = row.ClosedAt.Time
	}
	return sub
}
