package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

const runOverlapSQL = `SELECT COUNT(*) FROM batch_intake_run_budgets
WHERE opens_at_ns < ? AND closes_at_ns > ?`
const insertRunSQL = `INSERT INTO batch_intake_run_budgets
(window_id, host_id, opens_at_ns, closes_at_ns, max_unique_tasks, max_workers)
VALUES (?, ?, ?, ?, ?, ?)`
const insertApprovedRunItemSQL = `INSERT INTO batch_intake_run_approved_items
(window_id, item_id, project_id, task_key, scope_hash) VALUES (?, ?, ?, ?, ?)`
const getRunSQL = `SELECT host_id, opens_at_ns, closes_at_ns, max_unique_tasks, max_workers, admission_revision
FROM batch_intake_run_budgets WHERE window_id = ?`
const advanceRunRevisionSQL = `UPDATE batch_intake_run_budgets SET admission_revision=admission_revision+1
WHERE window_id=? AND admission_revision=? AND admission_revision < 9223372036854775807`
const getApprovedRunItemSQL = `SELECT project_id, task_key, scope_hash
FROM batch_intake_run_approved_items WHERE window_id = ? AND item_id = ?`
const listRunChargesSQL = `SELECT project_id, task_key, item_id, spawn_client_request_id, first_attempt_count
FROM batch_intake_run_charges WHERE window_id = ?`
const insertRunChargeSQL = `INSERT INTO batch_intake_run_charges
(window_id, project_id, task_key, item_id, spawn_client_request_id, first_attempt_count, first_claimed_at_ns) VALUES (?, ?, ?, ?, ?, ?, ?)`
const getRunReceiptSQL = `SELECT project_id, task_key, spawn_client_request_id, first_attempt_count, first_claimed_at_ns
FROM batch_intake_run_charges WHERE window_id=? AND item_id=?`

// ApprovedRunItem binds one canonical task identity to one exact persisted
// batch item. Establish canonical task identity from the verified tracker
// before calling this internal offline method; never from an arbitrary alias.
type ApprovedRunItem struct {
	Item domain.BatchIntakeItem
	Task domain.TaskBudgetKey
}

// ApprovedRunReceipt records the immutable first successful admission. It
// remains attributable even when the item is retried, released or deleted.
type ApprovedRunReceipt struct {
	WindowID             string
	ItemID               domain.BatchIntakeItemID
	Task                 domain.TaskBudgetKey
	SpawnClientRequestID string
	FirstAttemptCount    int64
	FirstClaimedAt       time.Time
}

// ReadApprovedBatchRunReceipt reads the first admission without granting
// capacity, authority or a fresh lease. Missing receipts are not inferred.
func (s *Store) ReadApprovedBatchRunReceipt(ctx context.Context, windowID string, itemID domain.BatchIntakeItemID) (ApprovedRunReceipt, bool, error) {
	out := ApprovedRunReceipt{WindowID: windowID, ItemID: itemID}
	var when int64
	err := s.readDB.QueryRowContext(ctx, getRunReceiptSQL, windowID, itemID).Scan(
		&out.Task.Project, &out.Task.Task, &out.SpawnClientRequestID, &out.FirstAttemptCount, &when)
	if errors.Is(err, sql.ErrNoRows) {
		return ApprovedRunReceipt{}, false, nil
	}
	if err != nil {
		return ApprovedRunReceipt{}, false, err
	}
	out.FirstClaimedAt = time.Unix(0, when).UTC()
	return out, true, nil
}

// OpenApprovedBatchRun is an offline-only foundation, not a public API.
// A caller must already hold explicit owner approval for the entire immutable
// window, caps and exact tasks. Restart resumes the saved window ID instead
// of opening a new overlapping allowance. Any conflict rolls everything back.
func (s *Store) OpenApprovedBatchRun(ctx context.Context, budget domain.NightTaskBudget, hostID string, maxWorkers int, items []ApprovedRunItem) error {
	if budget.WindowID == "" || strings.TrimSpace(budget.WindowID) != budget.WindowID ||
		hostID == "" || strings.TrimSpace(hostID) != hostID || budget.OpensAt.IsZero() ||
		!budget.ClosesAt.After(budget.OpensAt) ||
		!time.Unix(0, budget.OpensAt.UnixNano()).Equal(budget.OpensAt) ||
		!time.Unix(0, budget.ClosesAt.UnixNano()).Equal(budget.ClosesAt) || budget.MaxUniqueTasks <= 0 ||
		maxWorkers <= 0 || len(budget.Charged) != 0 || len(items) == 0 {
		return errors.New("invalid approved batch run")
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return err
	}
	defer s.writeMu.Unlock()
	return s.inTxDB(ctx, "open approved batch run", func(q *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("approval requires its own transaction")
		}
		var overlaps int
		if err := db.QueryRowContext(ctx, runOverlapSQL, budget.ClosesAt.UnixNano(), budget.OpensAt.UnixNano()).Scan(&overlaps); err != nil {
			return err
		}
		if overlaps != 0 {
			return errors.New("an approved run window already overlaps")
		}
		if _, err := db.ExecContext(ctx, insertRunSQL, budget.WindowID, hostID, budget.OpensAt.UnixNano(), budget.ClosesAt.UnixNano(), budget.MaxUniqueTasks, maxWorkers); err != nil {
			return err
		}
		for _, approved := range items {
			item, found, err := readRunItem(ctx, q, approved.Item.ID)
			if err != nil {
				return err
			}
			if !found || !samePendingRunItem(item, approved.Item) || item.AttemptCount != 0 ||
				approved.Task.Project != string(item.ProjectID) || approved.Task.Task == "" ||
				strings.TrimSpace(approved.Task.Task) != approved.Task.Task {
				return errors.New("approved run item does not match pending plan")
			}
			project, err := q.GetProject(ctx, item.ProjectID)
			if err != nil {
				return err
			}
			if project.ArchivedAt.Valid {
				return errors.New("approved project is archived")
			}
			hash, err := runItemScopeHash(item)
			if err != nil {
				return err
			}
			if _, err := db.ExecContext(ctx, insertApprovedRunItemSQL, budget.WindowID, item.ID, approved.Task.Project, approved.Task.Task, hash); err != nil {
				return err
			}
		}
		return nil
	})
}

// ReadApprovedBatchRunOccupancyBasis obtains the window revision, CDC high
// water, compact occupancy identity and floor together. It performs no
// database mutation; ordinary manual seed writes already invalidate it.
func (s *Store) ReadApprovedBatchRunOccupancyBasis(ctx context.Context, windowID string) (domain.AdmissionObservationBasis, error) {
	out, err := s.readApprovedRunOccupancy(ctx, windowID, false)
	return out.Basis, err
}

// ReadApprovedBatchRunOccupancyMembership reads the exact members contributing
// to the existing conservative floor in the same transaction as its basis.
// This is a read-only database projection, not runtime availability evidence.
func (s *Store) ReadApprovedBatchRunOccupancyMembership(ctx context.Context, windowID string) (domain.AdmissionOccupancyMembership, error) {
	return s.readApprovedRunOccupancy(ctx, windowID, true)
}

func (s *Store) readApprovedRunOccupancy(ctx context.Context, windowID string, members bool) (domain.AdmissionOccupancyMembership, error) {
	out := domain.AdmissionOccupancyMembership{Basis: domain.AdmissionObservationBasis{WindowID: windowID}}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return domain.AdmissionOccupancyMembership{}, err
	}
	defer s.writeMu.Unlock()
	err := s.inTxDB(ctx, "read approved batch run occupancy basis", func(_ *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("occupancy requires its own transaction")
		}
		var opens, closes int64
		var maxTasks, maxWorkers int
		if err := db.QueryRowContext(ctx, getRunSQL, windowID).Scan(&out.Basis.HostID, &opens, &closes, &maxTasks, &maxWorkers, &out.Basis.ReservationRevision); err != nil {
			return err
		}
		basis, err := readBatchRunOccupancyBasis(ctx, db)
		if err != nil {
			return err
		}
		out.Basis.DurableFloor, out.Basis.CDCSequence, out.Basis.OccupancyDigest = basis.Floor, basis.CDCSequence, basis.Digest
		if members {
			return readRunOccupancyMembers(ctx, db, &out)
		}
		return nil
	})
	if err != nil {
		return domain.AdmissionOccupancyMembership{}, err
	}
	return out, nil
}

// Exactly the same predicates as durableOccupancyFloorSQL. A mode-qualified
// recorded generation is an identity fence, not a liveness assertion. Missing
// or unsupported modes still occupy the floor with an unknown generation.
const runOccupancyWorkerMembersSQL = `SELECT id,
CASE WHEN session_mode = 'chat' AND controller_generation <> '' THEN 'chat:' || controller_generation
 WHEN session_mode = 'tui' AND runtime_launch_id <> '' THEN 'tui:' || runtime_launch_id
 ELSE '' END
FROM sessions WHERE kind='worker' AND is_terminated=0 ORDER BY id`

const runOccupancyUnlinkedMembersSQL = `SELECT i.id FROM batch_intake_items i
WHERE i.status = 'claimed' AND NOT EXISTS
 (SELECT 1 FROM sessions s WHERE s.id = i.session_id AND s.kind = 'worker' AND s.is_terminated = 0)
ORDER BY i.id`

func readRunOccupancyMembers(ctx context.Context, db runOccupancyQueryer, out *domain.AdmissionOccupancyMembership) error {
	out.Workers = make([]domain.AdmissionWorkerMember, 0)
	out.UnlinkedClaims = make([]string, 0)
	workers, err := db.QueryContext(ctx, runOccupancyWorkerMembersSQL)
	if err != nil {
		return err
	}
	defer func() { _ = workers.Close() }()
	for workers.Next() {
		var w domain.AdmissionWorkerMember
		if err := workers.Scan(&w.ID, &w.Generation); err != nil {
			return err
		}
		out.Workers = append(out.Workers, w)
	}
	if err := workers.Err(); err != nil {
		return err
	}
	if err := workers.Close(); err != nil {
		return err
	}
	claims, err := db.QueryContext(ctx, runOccupancyUnlinkedMembersSQL)
	if err != nil {
		return err
	}
	defer func() { _ = claims.Close() }()
	for claims.Next() {
		var id string
		if err := claims.Scan(&id); err != nil {
			return err
		}
		out.UnlinkedClaims = append(out.UnlinkedClaims, id)
	}
	if err := claims.Err(); err != nil {
		return err
	}
	if err := claims.Close(); err != nil {
		return err
	}
	if len(out.Workers)+len(out.UnlinkedClaims) != out.Basis.DurableFloor {
		return errors.New("occupancy membership does not match conservative floor")
	}
	return nil
}

// ReserveApprovedBatchRunItem is an offline-only atomic reservation. It is
// deliberately not wired to the live drain. The caller supplies dependency,
// actual account/workspace and complete occupancy evidence from outside the
// transaction. clock is a trusted local time source evaluated under the
// transaction, not a caller-controlled remote timestamp. RetryConfirmed is
// exact evidence for the same attempt, never
// a timeout inference. The current item/plan and durable occupancy are
// rechecked under the writer lock; all reads inside this tx are SQLite only.
func (s *Store) ReserveApprovedBatchRunItem(ctx context.Context, windowID string, expected domain.BatchIntakeItem, capacity domain.AdmissionCapacity,
	dependenciesConfirmed, routingConfirmed, retryConfirmed bool, clock func() time.Time, leaseExpiresAt time.Time,
) (domain.BatchIntakeItem, domain.BoundedDecision, error) {
	var claimed domain.BatchIntakeItem
	var decision domain.BoundedDecision
	hold := func(reason string) { decision = domain.BoundedDecision{Reason: reason} }
	if !dependenciesConfirmed || !routingConfirmed || clock == nil {
		hold("preconditions_unconfirmed")
		return claimed, decision, nil
	}
	if err := s.writeMu.LockContext(ctx); err != nil {
		return claimed, decision, err
	}
	defer s.writeMu.Unlock()
	err := s.inTxDB(ctx, "reserve approved batch run item", func(q *gen.Queries, db gen.DBTX) error {
		if db == nil {
			return errors.New("reservation requires its own transaction")
		}
		// Read the trusted local clock only after obtaining the writer and
		// transaction; an observation/window cannot remain valid while queued.
		now := clock()
		if now.IsZero() || !leaseExpiresAt.After(now) {
			hold("preconditions_unconfirmed")
			return nil
		}
		var hostID string
		var opens, closes, revision int64
		var maxWorkers int
		budget := domain.NightTaskBudget{WindowID: windowID}
		err := db.QueryRowContext(ctx, getRunSQL, windowID).Scan(&hostID, &opens, &closes, &budget.MaxUniqueTasks, &maxWorkers, &revision)
		if errors.Is(err, sql.ErrNoRows) {
			hold("night_budget_unavailable")
			return nil
		}
		if err != nil {
			return err
		}
		budget.OpensAt, budget.ClosesAt = time.Unix(0, opens), time.Unix(0, closes)
		if capacity.WindowID != windowID || capacity.HostID != hostID {
			hold("capacity_unverified")
			return nil
		}
		capacity.MaxWorkers = min(capacity.MaxWorkers, maxWorkers)
		if leaseExpiresAt.After(budget.ClosesAt) {
			hold("lease_exceeds_night_window")
			return nil
		}
		item, found, err := readRunItem(ctx, q, expected.ID)
		if err != nil {
			return err
		}
		if !found || !samePendingRunItem(item, expected) {
			hold("item_evidence_changed")
			return nil
		}
		project, err := q.GetProject(ctx, item.ProjectID)
		if err != nil {
			return err
		}
		if project.ArchivedAt.Valid {
			hold("project_archived")
			return nil
		}
		var key domain.TaskBudgetKey
		var approvedHash string
		err = db.QueryRowContext(ctx, getApprovedRunItemSQL, windowID, item.ID).Scan(&key.Project, &key.Task, &approvedHash)
		if errors.Is(err, sql.ErrNoRows) {
			hold("task_not_approved")
			return nil
		}
		if err != nil {
			return err
		}
		hash, err := runItemScopeHash(item)
		if err != nil {
			return err
		}
		if hash != approvedHash || key.Project != string(item.ProjectID) {
			hold("task_scope_changed")
			return nil
		}
		if item.AttemptCount > 0 && !retryConfirmed {
			hold("retry_evidence_unconfirmed")
			return nil
		}
		basis, err := readBatchRunOccupancyBasis(ctx, db)
		if err != nil {
			return err
		}
		if capacity.DurableFloor != basis.Floor || capacity.ReservationRevision != revision || capacity.Occupied < basis.Floor ||
			capacity.CDCSequence != basis.CDCSequence || capacity.OccupancyDigest != basis.Digest {
			hold("capacity_evidence_changed")
			return nil
		}

		rows, err := db.QueryContext(ctx, listRunChargesSQL, windowID)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		var sameItemCharged bool
		for rows.Next() {
			var k domain.TaskBudgetKey
			var id domain.BatchIntakeItemID
			var request string
			var firstAttempt int64
			if err := rows.Scan(&k.Project, &k.Task, &id, &request, &firstAttempt); err != nil {
				_ = rows.Close()
				return err
			}
			if k == key {
				if id != item.ID {
					_ = rows.Close()
					hold("task_already_reserved")
					return nil
				}
				if request != item.SpawnClientRequestID || firstAttempt != 1 || item.AttemptCount < firstAttempt {
					_ = rows.Close()
					hold("retry_receipt_mismatch")
					return nil
				}
				sameItemCharged = true
			}
			budget.Charged = append(budget.Charged, k)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		// A prior attempt with no run-specific receipt is not a safe retry.
		if item.AttemptCount > 0 && !sameItemCharged {
			hold("retry_receipt_missing")
			return nil
		}
		decision = domain.PreviewBoundedAdmission(now, budget, capacity, domain.BoundedAdmission{
			WindowID: windowID, HostID: hostID, Task: key, Approved: true, UnknownOutcome: item.Plan.UnknownOutcome,
		})
		if !decision.Admit {
			return nil
		}
		var ok bool
		claimed, ok, err = claimBatchIntakeItem(ctx, q, item.ID, now, leaseExpiresAt)
		if err != nil {
			return err
		}
		if !ok {
			hold("lease_not_acquired")
			return nil
		}
		if decision.Charge {
			if claimed.AttemptCount != 1 || claimed.SpawnClientRequestID != item.SpawnClientRequestID || strings.TrimSpace(claimed.SpawnClientRequestID) == "" {
				return errors.New("first admission identity changed")
			}
			if _, err = db.ExecContext(ctx, insertRunChargeSQL, windowID, key.Project, key.Task, item.ID,
				claimed.SpawnClientRequestID, claimed.AttemptCount, now.UnixNano()); err != nil {
				return err
			}
		}
		advanced, err := db.ExecContext(ctx, advanceRunRevisionSQL, windowID, revision)
		if err != nil {
			return err
		}
		n, err := advanced.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("capacity revision not advanced")
		}
		return nil
	})
	if err != nil {
		return domain.BatchIntakeItem{}, domain.BoundedDecision{}, err
	}
	return claimed, decision, nil
}

func readRunItem(ctx context.Context, q *gen.Queries, id domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error) {
	row, err := q.GetBatchIntakeItem(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.BatchIntakeItem{}, false, nil
	}
	if err != nil {
		return domain.BatchIntakeItem{}, false, err
	}
	item := batchIntakeItemFromGen(row)
	item.Plan, err = batchIntakeStoredPlanFacts(ctx, q, id)
	return item, err == nil, err
}

func samePendingRunItem(item, expected domain.BatchIntakeItem) bool {
	return item.ID == expected.ID && item.BatchID == expected.BatchID && item.ProjectID == expected.ProjectID &&
		item.SpawnClientRequestID == expected.SpawnClientRequestID && item.Prompt == expected.Prompt &&
		item.AttemptCount == expected.AttemptCount && item.Status == domain.BatchIntakePending &&
		expected.Status == domain.BatchIntakePending && item.SessionID == nil && expected.SessionID == nil &&
		item.Plan != nil && reflect.DeepEqual(item.Plan, expected.Plan)
}

// Scope hash is solely an internal exact-preimage check. It conveys no
// permission, canonical task identity, or provider/account evidence.
func runItemScopeHash(item domain.BatchIntakeItem) (string, error) {
	payload, err := json.Marshal(struct {
		ID                    domain.BatchIntakeItemID
		Batch                 string
		Project               domain.ProjectID
		ClientRequest, Prompt string
		Plan                  *domain.BatchIntakePlanFacts
	}{item.ID, item.BatchID, item.ProjectID, item.SpawnClientRequestID, item.Prompt, item.Plan})
	if err != nil {
		return "", err
	}
	digest := sha256.Sum256(payload)
	return hex.EncodeToString(digest[:]), nil
}
