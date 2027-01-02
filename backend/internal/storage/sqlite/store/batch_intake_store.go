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

// EnqueueBatchIntake atomically persists one submitted batch plan together
// with the owner-approved plan facts of each item. Items whose client request
// id already exists are not duplicated and gain no facts: the returned slice
// maps one-to-one onto the input and holds the durable rows in both cases,
// each with its stored plan facts or nil.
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
				if item.Plan != nil {
					if _, err := q.InsertBatchIntakePlanFacts(ctx, batchIntakePlanFactsToInsert(item.ID, *item.Plan)); err != nil {
						return err
					}
				}
				out = append(out, item)
				continue
			}
			row, err := q.GetBatchIntakeItemByClientRequest(ctx, item.SpawnClientRequestID)
			if err != nil {
				return err
			}
			existing := batchIntakeItemFromGen(row)
			facts, err := batchIntakeStoredPlanFacts(ctx, q, existing.ID)
			if err != nil {
				return err
			}
			existing.Plan = facts
			out = append(out, existing)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("enqueue batch intake: %w", err)
	}
	return out, nil
}

// GetBatchIntakeItem returns one durable batch item by id, with its approved
// plan facts when the authorized submission persisted them.
func (s *Store) GetBatchIntakeItem(ctx context.Context, id domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error) {
	row, err := s.qr.GetBatchIntakeItem(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BatchIntakeItem{}, false, nil
	}
	if err != nil {
		return domain.BatchIntakeItem{}, false, fmt.Errorf("get batch intake item %s: %w", id, err)
	}
	item := batchIntakeItemFromGen(row)
	facts, err := batchIntakeStoredPlanFacts(ctx, s.qr, id)
	if err != nil {
		return domain.BatchIntakeItem{}, false, err
	}
	item.Plan = facts
	return item, true, nil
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
	item := batchIntakeItemFromGen(row)
	facts, err := batchIntakeStoredPlanFacts(ctx, s.qr, item.ID)
	if err != nil {
		return domain.BatchIntakeItem{}, false, err
	}
	item.Plan = facts
	return item, true, nil
}

// ListBatchIntakeItems returns one batch's items in stable enqueue order,
// each with its approved plan facts when persisted.
func (s *Store) ListBatchIntakeItems(ctx context.Context, batchID string) ([]domain.BatchIntakeItem, error) {
	return listBatchIntakeItems(ctx, s.qr, batchID)
}

func listBatchIntakeItems(ctx context.Context, q *gen.Queries, batchID string) ([]domain.BatchIntakeItem, error) {
	rows, err := q.ListBatchIntakeItems(ctx, batchID)
	if err != nil {
		return nil, fmt.Errorf("list batch intake items %s: %w", batchID, err)
	}
	plans, err := q.ListBatchIntakePlanFactsByBatch(ctx, batchID)
	if err != nil {
		return nil, fmt.Errorf("list batch intake plan facts %s: %w", batchID, err)
	}
	byItem := make(map[domain.BatchIntakeItemID]*domain.BatchIntakePlanFacts, len(plans))
	for _, row := range plans {
		facts, err := batchIntakePlanFactsFromGen(gen.GetBatchIntakePlanFactsByItemRow{
			Repository:     row.Repository,
			Revision:       row.Revision,
			Harness:        row.Harness,
			Provider:       row.Provider,
			Account:        row.Account,
			AllowedHosts:   row.AllowedHosts,
			Needs:          row.Needs,
			SpawnIssue:     row.SpawnIssue,
			Worktree:       row.Worktree,
			Heavy:          row.Heavy,
			UnknownOutcome: row.UnknownOutcome,
		})
		if err != nil {
			return nil, fmt.Errorf("list batch intake plan facts for item %s: %w", row.ItemID, err)
		}
		byItem[domain.BatchIntakeItemID(row.ItemID)] = facts
	}
	items := make([]domain.BatchIntakeItem, 0, len(rows))
	for _, row := range rows {
		item := batchIntakeItemFromGen(row)
		if facts := byItem[item.ID]; facts != nil {
			item.Plan = facts
		}
		items = append(items, item)
	}
	return items, nil
}

// batchIntakeStoredPlanFacts reads the approved plan facts one row was
// submitted with; a row submitted without them reports nil and stays
// fail-closed.
func batchIntakeStoredPlanFacts(ctx context.Context, q *gen.Queries, id domain.BatchIntakeItemID) (*domain.BatchIntakePlanFacts, error) {
	row, err := q.GetBatchIntakePlanFactsByItem(ctx, string(id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get batch intake plan facts %s: %w", id, err)
	}
	facts, err := batchIntakePlanFactsFromGen(row)
	if err != nil {
		return nil, fmt.Errorf("decode batch intake plan facts for item %s: %w", id, err)
	}
	return facts, nil
}

// A missing plan is valid for legacy items. Returning nil for corrupt facts
// would silently drop host and dependency constraints during a claim.
func batchIntakePlanFactsFromGen(row gen.GetBatchIntakePlanFactsByItemRow) (*domain.BatchIntakePlanFacts, error) {
	var allowed []string
	var needs []domain.TaskDependency
	if err := json.Unmarshal([]byte(row.AllowedHosts), &allowed); err != nil {
		return nil, fmt.Errorf("decode allowed_hosts: %w", err)
	}
	if err := json.Unmarshal([]byte(row.Needs), &needs); err != nil {
		return nil, fmt.Errorf("decode needs: %w", err)
	}
	return &domain.BatchIntakePlanFacts{
		Repository:     row.Repository,
		Revision:       row.Revision,
		Harness:        row.Harness,
		Provider:       row.Provider,
		Account:        row.Account,
		AllowedHosts:   allowed,
		Needs:          needs,
		SpawnIssue:     row.SpawnIssue,
		Worktree:       row.Worktree,
		Heavy:          row.Heavy != 0,
		UnknownOutcome: row.UnknownOutcome != 0,
	}, nil
}

// ClaimNextBatchIntakeItem leases the oldest eligible pending item. This
// per-item primitive does not establish independent execution capacity;
// callers using it for offline queue planning must supply their own authority.
func (s *Store) ClaimNextBatchIntakeItem(ctx context.Context, now, leaseExpiresAt time.Time, skipped ...domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error) {
	return s.claimNextBatchIntakeItem(ctx, now, leaseExpiresAt, false, skipped...)
}

// ClaimNextBatchIntakeItemIfIdle is the daemon's live singleton claim.
// Until actual bound capacity exists, no linked or unlinked claim can
// coexist with another live admission. The preceding pending-state receipt
// is returned only to this path, not persisted in the claimed row.
func (s *Store) ClaimNextBatchIntakeItemIfIdle(ctx context.Context, now, leaseExpiresAt time.Time, skipped ...domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error) {
	return s.claimNextBatchIntakeItem(ctx, now, leaseExpiresAt, true, skipped...)
}

func (s *Store) claimNextBatchIntakeItem(ctx context.Context, now, leaseExpiresAt time.Time, ifIdle bool, skipped ...domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error) {
	// json_each(null) contains one NULL, which would exclude every candidate.
	if skipped == nil {
		skipped = []domain.BatchIntakeItemID{}
	}
	excluded, err := json.Marshal(skipped)
	if err != nil {
		return domain.BatchIntakeItem{}, false, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var claimed domain.BatchIntakeItem
	found := false
	err = s.inTx(ctx, "claim batch intake item", func(q *gen.Queries) error {
		if ifIdle {
			// Check within the writer transaction, including all unresolved
			// unlinked or expired claims. ReserveBatchIntakeItem shares this
			// singleton contract; the generic offline primitive does not.
			count, err := q.CountClaimedBatchIntakeItems(ctx)
			if err != nil || count != 0 {
				return err
			}
		}
		candidate, err := q.GetNextClaimableBatchIntakeItem(ctx, string(excluded))
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		claimed, found, err = claimBatchIntakeItem(ctx, q, candidate.ID, now, leaseExpiresAt)
		if ifIdle && err == nil && found {
			// Internal admission receipt from the preceding pending state.
			// The durable claimed row itself still has its error cleared.
			claimed.ErrorMessage = candidate.ErrorMessage.String
		}
		return err
	})
	if err != nil {
		return domain.BatchIntakeItem{}, false, fmt.Errorf("claim batch intake item: %w", err)
	}
	return claimed, found, nil
}

// ReserveBatchIntakeItem selects and leases at most one item while the single
// dispatch slot is idle. choose runs under the writer lock and must only inspect
// the supplied snapshot. An empty ID leaves the queue unchanged.
func (s *Store) ReserveBatchIntakeItem(
	ctx context.Context, batchID string, now, leaseExpiresAt time.Time,
	choose func([]domain.BatchIntakeItem) domain.BatchIntakeItemID,
) (domain.BatchIntakeItem, bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var claimed domain.BatchIntakeItem
	var found bool
	err := s.inTx(ctx, "reserve batch intake item", func(q *gen.Queries) error {
		count, err := q.CountClaimedBatchIntakeItems(ctx)
		if err != nil || count != 0 {
			return err
		}
		items, err := listBatchIntakeItems(ctx, q, batchID)
		if err != nil || len(items) == 0 {
			return err
		}
		active := make(map[domain.ProjectID]bool)
		eligible := make(map[domain.BatchIntakeItemID]bool)
		pending := items[:0]
		for _, item := range items {
			if item.Status != domain.BatchIntakePending || item.Plan == nil || item.SessionID != nil {
				continue
			}
			if _, seen := active[item.ProjectID]; !seen {
				project, err := q.GetProject(ctx, item.ProjectID)
				if err != nil {
					return err
				}
				active[item.ProjectID] = !project.ArchivedAt.Valid
			}
			if active[item.ProjectID] {
				pending = append(pending, item)
				eligible[item.ID] = true
			}
		}
		id := choose(pending)
		if id == "" {
			return nil
		}
		if !eligible[id] {
			return errors.New("selection outside pending batch plan")
		}
		claimed, found, err = claimBatchIntakeItem(ctx, q, id, now, leaseExpiresAt)
		return err
	})
	if err != nil {
		return domain.BatchIntakeItem{}, false, err
	}
	return claimed, found, nil
}

func claimBatchIntakeItem(ctx context.Context, q *gen.Queries, id domain.BatchIntakeItemID, now, leaseExpiresAt time.Time) (domain.BatchIntakeItem, bool, error) {
	rows, err := q.ClaimBatchIntakeItem(ctx, gen.ClaimBatchIntakeItemParams{
		ClaimedAt:      timePtrToNullTime(&now),
		LeaseExpiresAt: timePtrToNullTime(&leaseExpiresAt),
		UpdatedAt:      now,
		ID:             id,
	})
	if err != nil || rows == 0 {
		return domain.BatchIntakeItem{}, false, err
	}
	row, err := q.GetBatchIntakeItem(ctx, id)
	if err != nil {
		return domain.BatchIntakeItem{}, false, err
	}
	item := batchIntakeItemFromGen(row)
	item.Plan, err = batchIntakeStoredPlanFacts(ctx, q, id)
	return item, true, err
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

// CompleteLinkedBatchIntakeItem settles only the exact existing session link
// and attempt. Unlike the legacy completion API, it cannot create, replace or
// resurrect a link while acknowledging a report, including on a lost response.
func (s *Store) CompleteLinkedBatchIntakeItem(ctx context.Context, id domain.BatchIntakeItemID, attempt int64, sessionID domain.SessionID, now time.Time) (bool, error) {
	if sessionID == "" {
		return false, nil
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return false, err
	}
	defer s.writeMu.Unlock()
	var applied bool
	err := s.inTxDB(ctx, "complete linked batch intake item", func(_ *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("linked settlement requires its own transaction")
		}
		result, err := db.ExecContext(ctx, `UPDATE batch_intake_items
SET status = 'done', finished_at = ?, claimed_at = NULL,
    lease_expires_at = NULL, error_message = NULL, updated_at = ?
WHERE id = ? AND status = 'claimed' AND attempt_count = ? AND session_id = ?`,
			timePtrToNullTime(&now), now, id, attempt, sessionID)
		if err != nil {
			return err
		}
		rows, err := result.RowsAffected()
		applied = err == nil && rows > 0
		return err
	})
	return err == nil && applied, err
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

// ReleaseBatchIntakeItem returns one claim to pending behind its attempt
// count, so a stale dispatcher cannot release someone else's lease.
func (s *Store) ReleaseBatchIntakeItem(ctx context.Context, id domain.BatchIntakeItemID, attempt int64, message string, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.qw.ReleaseBatchIntakeItem(ctx, gen.ReleaseBatchIntakeItemParams{
		ErrorMessage: nullableString(message),
		UpdatedAt:    now,
		ID:           id,
		AttemptCount: attempt,
	})
	if err != nil {
		return false, fmt.Errorf("release batch intake item %s: %w", id, err)
	}
	return rows > 0, nil
}

// ReleaseUnstartedBatchIntakeItemLeases returns claims that never produced a
// session to pending. Claims with a linked session belong to the running slot
// and are resolved by observing the session's durable terminal fact.
func (s *Store) ReleaseUnstartedBatchIntakeItemLeases(ctx context.Context, message string, now time.Time) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.qw.ReleaseUnstartedBatchIntakeItemLeases(ctx, gen.ReleaseUnstartedBatchIntakeItemLeasesParams{
		ErrorMessage: nullableString(message),
		UpdatedAt:    now,
	})
	if err != nil {
		return 0, fmt.Errorf("release unstarted batch intake leases: %w", err)
	}
	return rows, nil
}

// MarkBatchIntakeItemStarted links the spawned session to the claim behind its
// attempt count. The item stays claimed: claimed means started and running,
// never a terminal outcome.
func (s *Store) MarkBatchIntakeItemStarted(ctx context.Context, id domain.BatchIntakeItemID, attempt int64, sessionID domain.SessionID, now time.Time) (bool, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.qw.MarkBatchIntakeItemStarted(ctx, gen.MarkBatchIntakeItemStartedParams{
		SessionID:    &sessionID,
		UpdatedAt:    now,
		ID:           id,
		AttemptCount: attempt,
	})
	if err != nil {
		return false, fmt.Errorf("mark batch intake item %s started: %w", id, err)
	}
	return rows > 0, nil
}

// ListClaimedBatchIntakeItemsWithSession returns the claims that hold a
// running session — the durable picture of the occupied dispatch slot.
func (s *Store) ListClaimedBatchIntakeItemsWithSession(ctx context.Context) ([]domain.BatchIntakeItem, error) {
	rows, err := s.qr.ListClaimedBatchIntakeItemsWithSession(ctx)
	if err != nil {
		return nil, fmt.Errorf("list claimed batch intake items with session: %w", err)
	}
	items := make([]domain.BatchIntakeItem, 0, len(rows))
	for _, row := range rows {
		items = append(items, batchIntakeItemFromGen(row))
	}
	return items, nil
}

// CountClaimedBatchIntakeItems reports how many rows currently hold a lease.
func (s *Store) CountClaimedBatchIntakeItems(ctx context.Context) (int64, error) {
	count, err := s.qr.CountClaimedBatchIntakeItems(ctx)
	if err != nil {
		return 0, fmt.Errorf("count claimed batch intake items: %w", err)
	}
	return count, nil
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

func batchIntakePlanFactsToInsert(id domain.BatchIntakeItemID, facts domain.BatchIntakePlanFacts) gen.InsertBatchIntakePlanFactsParams {
	allowed, err := json.Marshal(facts.AllowedHosts)
	if err != nil {
		allowed = []byte("[]")
	}
	needs, err := json.Marshal(facts.Needs)
	if err != nil {
		needs = []byte("[]")
	}
	heavy, unknown := int64(0), int64(0)
	if facts.Heavy {
		heavy = 1
	}
	if facts.UnknownOutcome {
		unknown = 1
	}
	return gen.InsertBatchIntakePlanFactsParams{
		ItemID:         string(id),
		Repository:     facts.Repository,
		Revision:       facts.Revision,
		Harness:        facts.Harness,
		Provider:       facts.Provider,
		Account:        facts.Account,
		AllowedHosts:   string(allowed),
		Needs:          string(needs),
		SpawnIssue:     facts.SpawnIssue,
		Worktree:       facts.Worktree,
		Heavy:          heavy,
		UnknownOutcome: unknown,
	}
}
