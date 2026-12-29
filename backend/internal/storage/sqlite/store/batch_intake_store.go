package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// EnqueueBatchIntake atomically persists one submitted batch plan. Items whose
// client request id already exists are not duplicated; the returned slice maps
// one-to-one onto the input and holds the durable rows in both cases.
func (s *Store) EnqueueBatchIntake(ctx context.Context, items []domain.BatchIntakeItem) ([]domain.BatchIntakeItem, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	out := make([]domain.BatchIntakeItem, 0, len(items))
	err := s.inTx(ctx, "enqueue batch intake", func(q *gen.Queries) error {
		out = out[:0]
		for _, item := range items {
			rows, err := q.InsertBatchIntakeItem(ctx, batchIntakeItemToInsert(item))
			if err != nil {
				return err
			}
			if rows > 0 {
				out = append(out, item)
				continue
			}
			row, err := q.GetBatchIntakeItemByClientRequest(ctx, item.SpawnClientRequestID)
			if err != nil {
				return err
			}
			out = append(out, batchIntakeItemFromGen(row))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("enqueue batch intake: %w", err)
	}
	return out, nil
}

// GetBatchIntakeItem returns one durable batch item by id.
func (s *Store) GetBatchIntakeItem(ctx context.Context, id domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error) {
	row, err := s.qr.GetBatchIntakeItem(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BatchIntakeItem{}, false, nil
	}
	if err != nil {
		return domain.BatchIntakeItem{}, false, fmt.Errorf("get batch intake item %s: %w", id, err)
	}
	return batchIntakeItemFromGen(row), true, nil
}

// GetBatchIntakeItemByClientRequest resolves the durable item behind one
// client request id, for replay reconciliation.
func (s *Store) GetBatchIntakeItemByClientRequest(ctx context.Context, clientRequestID string) (domain.BatchIntakeItem, bool, error) {
	row, err := s.qr.GetBatchIntakeItemByClientRequest(ctx, clientRequestID)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BatchIntakeItem{}, false, nil
	}
	if err != nil {
		return domain.BatchIntakeItem{}, false, fmt.Errorf("get batch intake item by client request %s: %w", clientRequestID, err)
	}
	return batchIntakeItemFromGen(row), true, nil
}

// ListBatchIntakeItems returns one batch's items in stable enqueue order.
func (s *Store) ListBatchIntakeItems(ctx context.Context, batchID string) ([]domain.BatchIntakeItem, error) {
	rows, err := s.qr.ListBatchIntakeItems(ctx, batchID)
	if err != nil {
		return nil, fmt.Errorf("list batch intake items %s: %w", batchID, err)
	}
	items := make([]domain.BatchIntakeItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, batchIntakeItemFromGen(row))
	}
	return items, nil
}

// ClaimNextBatchIntakeItem leases the oldest eligible item: pending, or
// claimed with an expired lease. Independent items of one batch never block
// each other — the predicate has no active-sibling clause.
func (s *Store) ClaimNextBatchIntakeItem(ctx context.Context, now, leaseExpiresAt time.Time) (domain.BatchIntakeItem, bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var claimed domain.BatchIntakeItem
	found := false
	err := s.inTx(ctx, "claim batch intake item", func(q *gen.Queries) error {
		candidate, err := q.GetNextClaimableBatchIntakeItem(ctx, timePtrToNullTime(&now))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		rows, err := q.ClaimBatchIntakeItem(ctx, gen.ClaimBatchIntakeItemParams{
			ClaimedAt:        timePtrToNullTime(&now),
			LeaseExpiresAt:   timePtrToNullTime(&leaseExpiresAt),
			UpdatedAt:        now,
			ID:               candidate.ID,
			LeaseExpiresAt_2: timePtrToNullTime(&now),
		})
		if err != nil || rows == 0 {
			return err
		}
		row, err := q.GetBatchIntakeItem(ctx, candidate.ID)
		if err != nil {
			return err
		}
		claimed, found = batchIntakeItemFromGen(row), true
		return nil
	})
	if err != nil {
		return domain.BatchIntakeItem{}, false, fmt.Errorf("claim batch intake item: %w", err)
	}
	return claimed, found, nil
}

// CompleteBatchIntakeItem records one item's successful dispatch with its
// session. attempt is the AttemptCount the claim returned: only the claim
// that still holds the row may settle it; any other attempt changes nothing.
func (s *Store) CompleteBatchIntakeItem(ctx context.Context, id domain.BatchIntakeItemID, attempt int64, sessionID domain.SessionID, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.qw.CompleteBatchIntakeItem(ctx, gen.CompleteBatchIntakeItemParams{
		SessionID:    &sessionID,
		FinishedAt:   timePtrToNullTime(&now),
		UpdatedAt:    now,
		ID:           id,
		AttemptCount: attempt,
	})
	if err != nil {
		return false, fmt.Errorf("complete batch intake item %s: %w", id, err)
	}
	return rows > 0, nil
}

// FailBatchIntakeItem terminally records the dispatch failure of the claim
// attempt that holds the row; any other attempt changes nothing.
func (s *Store) FailBatchIntakeItem(ctx context.Context, id domain.BatchIntakeItemID, attempt int64, message string, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.qw.FailBatchIntakeItem(ctx, gen.FailBatchIntakeItemParams{
		FinishedAt:   timePtrToNullTime(&now),
		ErrorMessage: nullableString(message),
		UpdatedAt:    now,
		ID:           id,
		AttemptCount: attempt,
	})
	if err != nil {
		return false, fmt.Errorf("fail batch intake item %s: %w", id, err)
	}
	return rows > 0, nil
}

// ReleaseExpiredBatchIntakeItemLeases returns every expired claim to pending.
func (s *Store) ReleaseExpiredBatchIntakeItemLeases(ctx context.Context, message string, now time.Time) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.qw.ReleaseExpiredBatchIntakeItemLeases(ctx, gen.ReleaseExpiredBatchIntakeItemLeasesParams{
		ErrorMessage:   nullableString(message),
		UpdatedAt:      now,
		LeaseExpiresAt: timePtrToNullTime(&now),
	})
	if err != nil {
		return 0, fmt.Errorf("release expired batch intake leases: %w", err)
	}
	return rows, nil
}

// BatchIntakeRollup counts one batch's items per durable status at read time.
func (s *Store) BatchIntakeRollup(ctx context.Context, batchID string) (domain.BatchIntakeRollup, error) {
	rows, err := s.qr.RollupBatchIntakeItems(ctx, batchID)
	if err != nil {
		return domain.BatchIntakeRollup{}, fmt.Errorf("roll up batch intake items %s: %w", batchID, err)
	}
	var rollup domain.BatchIntakeRollup
	for _, row := range rows {
		switch row.Status {
		case domain.BatchIntakePending:
			rollup.Pending = row.ItemCount
		case domain.BatchIntakeClaimed:
			rollup.Claimed = row.ItemCount
		case domain.BatchIntakeDone:
			rollup.Done = row.ItemCount
		case domain.BatchIntakeFailed:
			rollup.Failed = row.ItemCount
		}
	}
	return rollup, nil
}

func batchIntakeItemToInsert(rec domain.BatchIntakeItem) gen.InsertBatchIntakeItemParams {
	return gen.InsertBatchIntakeItemParams{
		ID:                   rec.ID,
		BatchID:              rec.BatchID,
		ProjectID:            rec.ProjectID,
		SpawnClientRequestID: rec.SpawnClientRequestID,
		Prompt:               rec.Prompt,
		SessionID:            rec.SessionID,
		Status:               rec.Status,
		AttemptCount:         rec.AttemptCount,
		ClaimedAt:            timePtrToNullTime(rec.ClaimedAt),
		LeaseExpiresAt:       timePtrToNullTime(rec.LeaseExpiresAt),
		FinishedAt:           timePtrToNullTime(rec.FinishedAt),
		ErrorMessage:         nullableString(rec.ErrorMessage),
		CreatedAt:            rec.CreatedAt,
		UpdatedAt:            rec.UpdatedAt,
	}
}

func batchIntakeItemFromGen(row gen.BatchIntakeItem) domain.BatchIntakeItem {
	return domain.BatchIntakeItem{
		ID:                   row.ID,
		BatchID:              row.BatchID,
		ProjectID:            row.ProjectID,
		SpawnClientRequestID: row.SpawnClientRequestID,
		Prompt:               row.Prompt,
		SessionID:            row.SessionID,
		Status:               row.Status,
		AttemptCount:         row.AttemptCount,
		ClaimedAt:            nullTimeToTimePtr(row.ClaimedAt),
		LeaseExpiresAt:       nullTimeToTimePtr(row.LeaseExpiresAt),
		FinishedAt:           nullTimeToTimePtr(row.FinishedAt),
		ErrorMessage:         row.ErrorMessage.String,
		CreatedAt:            row.CreatedAt,
		UpdatedAt:            row.UpdatedAt,
	}
}
