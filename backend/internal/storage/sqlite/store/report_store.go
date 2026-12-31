package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/gen"
)

// CreateReport atomically persists one validated pending report and all outputs.
func (s *Store) CreateReport(ctx context.Context, rec domain.ReportRecord) (domain.ReportRecord, error) {
	if err := rec.Validate(); err != nil {
		return domain.ReportRecord{}, err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	// Keep the V1 fallback readable by older ledger consumers.
	state, claim := rec.State, domain.ReportState("")
	switch state {
	case domain.ReportWaiting:
		state, claim = domain.ReportCheckpoint, rec.State
	case domain.ReportBlocked:
		state, claim = domain.ReportNeedsInput, rec.State
	}
	var row gen.Delivery
	err := s.inTx(ctx, "create report", func(q *gen.Queries) error {
		var err error
		row, err = q.CreateReport(ctx, gen.CreateReportParams{
			ID: rec.ID, SessionID: string(rec.SessionID), ProjectID: string(rec.ProjectID),
			State: string(state), WorkerClaim: string(claim), WaitCondition: rec.WaitCondition, WaitUntil: timeToNullTime(rec.WaitUntil), Note: rec.Note, Message: rec.Message,
			CreatedAt: rec.CreatedAt, AvailableAt: rec.AvailableAt,
			SettlementDeadline: timeToNullTime(rec.SettlementDeadline), RepeatCount: rec.RepeatCount,
		})
		if errors.Is(err, sql.ErrNoRows) {
			return domain.ErrReportExists
		}
		if err != nil {
			return err
		}
		for i, output := range rec.Outputs {
			if err := q.CreateReportOutput(ctx, gen.CreateReportOutputParams{
				ReportID: rec.ID, Position: int64(i), Kind: string(output.Kind),
				Reference: output.Reference, Label: output.Label,
			}); err != nil {
				return err
			}
		}
		return journalDeliveryEvents(ctx, q, []gen.Delivery{row},
			"", string(domain.ReportPending), domain.DeliveryEventEmitted, "", rec.CreatedAt)
	})
	if errors.Is(err, domain.ErrReportExists) {
		existing, ok, readErr := s.GetReport(ctx, rec.ID)
		if readErr != nil {
			return domain.ReportRecord{}, readErr
		}
		if ok {
			return existing, domain.ErrReportExists
		}
	}
	if err != nil {
		return domain.ReportRecord{}, fmt.Errorf("create report %s: %w", rec.ID, err)
	}
	created := reportFromGen(row)
	created.Outputs = append([]domain.ReportOutput(nil), rec.Outputs...)
	return created, nil
}

// GetReport returns one report by durable ID with its ordered outputs.
func (s *Store) GetReport(ctx context.Context, id string) (domain.ReportRecord, bool, error) {
	row, err := s.qr.GetReport(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return domain.ReportRecord{}, false, nil
	}
	if err != nil {
		return domain.ReportRecord{}, false, fmt.Errorf("get report %s: %w", id, err)
	}
	rec, err := s.reportWithOutputs(ctx, row)
	if err != nil {
		return domain.ReportRecord{}, false, err
	}
	return rec, true, nil
}

// ListReportsBySession returns a worker's reports in creation order.
func (s *Store) ListReportsBySession(ctx context.Context, id domain.SessionID) ([]domain.ReportRecord, error) {
	rows, err := s.qr.ListReportsBySession(ctx, string(id))
	if err != nil {
		return nil, fmt.Errorf("list reports: %w", err)
	}
	return s.reportsWithOutputs(ctx, rows)
}

// ListReportedPRURLs returns only a worker's structured created-PR outputs.
func (s *Store) ListReportedPRURLs(ctx context.Context, id domain.SessionID) ([]string, error) {
	urls, err := s.qr.ListReportedPRURLs(ctx, string(id))
	if err != nil {
		return nil, fmt.Errorf("list reported PR URLs for %s: %w", id, err)
	}
	return urls, nil
}

// ListReportsByProject is the read-only persisted report projection. Consumers
// such as Project Summary do not participate in the delivery claim lifecycle.
func (s *Store) ListReportsByProject(ctx context.Context, id domain.ProjectID) ([]domain.ReportRecord, error) {
	rows, err := s.qr.ListReportsByProject(ctx, string(id))
	if err != nil {
		return nil, fmt.Errorf("list project reports: %w", err)
	}
	return s.reportsWithOutputs(ctx, rows)
}

// ClaimPendingReportBatch limits scheduling, batching and claiming to one
// durable recipient. Only archive retirement may claim across recipients.
func (s *Store) ClaimPendingReportBatch(ctx context.Context, projectID domain.ProjectID, recipient domain.SessionID, token string, at time.Time) ([]domain.ReportRecord, error) {
	if projectID == "" || token == "" || at.IsZero() {
		return nil, domain.ErrInvalidReport
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var rows []gen.Delivery
	err := s.inTx(ctx, "claim project report batch", func(q *gen.Queries) error {
		if recipient != "" {
			if err := q.MarkUnroutableReports(ctx, gen.MarkUnroutableReportsParams{
				ProjectID: string(projectID), Recipient: sql.NullString{String: string(recipient), Valid: true},
			}); err != nil {
				return err
			}
		}
		scheduled, err := q.ListPendingReportsByProjectSchedule(ctx, gen.ListPendingReportsByProjectScheduleParams{
			ProjectID: string(projectID), Recipient: string(recipient), RowLimit: 1,
		})
		if err != nil || len(scheduled) == 0 {
			return err
		}
		batchID := scheduled[0].DeliveryBatchID
		if batchID == "" {
			batchID = "report-batch:" + scheduled[0].ID
			if err := q.AssignPendingReportsToBatch(ctx, gen.AssignPendingReportsToBatchParams{
				DeliveryBatchID: batchID, ProjectID: string(projectID), Recipient: string(recipient),
			}); err != nil {
				return err
			}
		}
		rows, err = q.ClaimPendingReportsByBatch(ctx, gen.ClaimPendingReportsByBatchParams{
			ProjectID: string(projectID), DeliveryBatchID: batchID, Recipient: string(recipient),
			ClaimToken: token, ClaimedAt: timeToNullTime(at),
		})
		if err != nil {
			return err
		}
		return journalDeliveryEvents(ctx, q, rows,
			string(domain.ReportPending), string(domain.ReportClaimed), domain.DeliveryEventDeliveryAttempt, "", at)
	})
	if err != nil {
		return nil, fmt.Errorf("claim project report batch: %w", err)
	}
	return s.reportsWithOutputs(ctx, orderedReportRows(rows))
}

// runDeliveryBatchTransition runs one token-fenced batch transition and its
// journal append in a single transaction: the transition's returned rows feed
// the journal, so a journal failure rolls the transition back.
func (s *Store) runDeliveryBatchTransition(ctx context.Context, what string, at time.Time, transition func(q *gen.Queries) ([]gen.Delivery, error), fromState, toState, cause, reason string) ([]gen.Delivery, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var rows []gen.Delivery
	err := s.inTx(ctx, what, func(q *gen.Queries) error {
		var err error
		rows, err = transition(q)
		if err != nil {
			return err
		}
		return journalDeliveryEvents(ctx, q, rows, fromState, toState, cause, reason, at)
	})
	return rows, err
}

// MarkPendingReportsRecipientless records why a project's unread report rows
// are not being delivered: the drain found no live recipient and left the rows
// unread under pull semantics. No state transition, so no journal event; the
// rows' last_error is the readable reason, and a later claim clears it.
func (s *Store) MarkPendingReportsRecipientless(ctx context.Context, projectID domain.ProjectID, reason string) (int, error) {
	if projectID == "" || reason == "" {
		return 0, domain.ErrInvalidReport
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	rows, err := s.qw.MarkRecipientlessPendingReports(ctx, gen.MarkRecipientlessPendingReportsParams{
		ProjectID: string(projectID), Reason: reason,
	})
	if err != nil {
		return 0, fmt.Errorf("mark recipient-less pending reports: %w", err)
	}
	return len(rows), nil
}

// AcknowledgeReportBatch completes only the project batch holding token.
func (s *Store) AcknowledgeReportBatch(ctx context.Context, projectID domain.ProjectID, token string, at time.Time) (int, error) {
	if projectID == "" || token == "" || at.IsZero() {
		return 0, domain.ErrInvalidReport
	}
	rows, err := s.runDeliveryBatchTransition(ctx, "acknowledge project report batch", at,
		func(q *gen.Queries) ([]gen.Delivery, error) {
			return q.AcknowledgeReportBatch(ctx, gen.AcknowledgeReportBatchParams{
				ProjectID: string(projectID), ClaimToken: token, AcknowledgedAt: timeToNullTime(at),
			})
		},
		string(domain.ReportClaimed), string(domain.ReportAcknowledged), domain.DeliveryEventAcknowledged, "")
	if err != nil {
		return 0, fmt.Errorf("acknowledge project report batch: %w", err)
	}
	return len(rows), nil
}

// ReleaseReportBatch returns the matching project batch to pending without
// moving any report's original deadline later.
func (s *Store) ReleaseReportBatch(ctx context.Context, projectID domain.ProjectID, token string, at time.Time, lastError string) (int, error) {
	if projectID == "" || token == "" || at.IsZero() {
		return 0, domain.ErrInvalidReport
	}
	rows, err := s.runDeliveryBatchTransition(ctx, "release project report batch", at,
		func(q *gen.Queries) ([]gen.Delivery, error) {
			return q.ReleaseReportBatch(ctx, gen.ReleaseReportBatchParams{
				ProjectID: string(projectID), ClaimToken: token, AvailableAt: at, LastError: lastError,
			})
		},
		string(domain.ReportClaimed), string(domain.ReportPending), domain.DeliveryEventReleased, lastError)
	if err != nil {
		return 0, fmt.Errorf("release project report batch: %w", err)
	}
	return len(rows), nil
}

// SupersedePendingReports retires a worker's undelivered reports terminally
// when a new prompt reaches the session (fork issue #240): the reports
// describe the previous task, and delivering them after a fresh instruction
// would present stale work as current status. Pending and claimed rows both
// retire as stale — the ledger's terminal state — with the reason in
// last_error; a claim released by a failed cycle or restart requeue must not
// come back as a post-prompt delivery. The in-flight attempt's token-fenced
// ack and defer become no-ops, which the coordinator reports as a lost claim.
func (s *Store) SupersedePendingReports(ctx context.Context, sessionID domain.SessionID, reason string) (int, error) {
	return s.supersedeSessionReports(ctx, sessionID, domain.DeliveryEventRepromptSuperseded, reason)
}

// SupersedeSessionReports is the generic terminal retirement of one session's
// undelivered deliveries: the caller names the journal cause class (a fresh
// prompt supersedes; the source's termination finalizes, fork issue #279),
// the reason travels verbatim into last_error and the journal.
func (s *Store) SupersedeSessionReports(ctx context.Context, sessionID domain.SessionID, cause, reason string) (int, error) {
	return s.supersedeSessionReports(ctx, sessionID, cause, reason)
}

func (s *Store) supersedeSessionReports(ctx context.Context, sessionID domain.SessionID, cause, reason string) (int, error) {
	if sessionID == "" || reason == "" || cause == "" {
		return 0, domain.ErrInvalidReport
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	retired := 0
	err := s.inTx(ctx, "supersede pending reports", func(q *gen.Queries) error {
		// Split by prior state so the journal records the precise from-state
		// instead of an ambiguous "undelivered" for rows that retire from
		// either pending or claimed.
		pending, err := q.SupersedeSessionPendingReports(ctx, gen.SupersedeSessionPendingReportsParams{
			SessionID: string(sessionID), Reason: reason,
		})
		if err != nil {
			return err
		}
		if err := journalDeliveryEvents(ctx, q, pending,
			string(domain.ReportPending), string(domain.ReportStale), cause, reason, time.Now().UTC()); err != nil {
			return err
		}
		claimed, err := q.SupersedeSessionClaimedReports(ctx, gen.SupersedeSessionClaimedReportsParams{
			SessionID: string(sessionID), Reason: reason,
		})
		if err != nil {
			return err
		}
		if err := journalDeliveryEvents(ctx, q, claimed,
			string(domain.ReportClaimed), string(domain.ReportStale), cause, reason, time.Now().UTC()); err != nil {
			return err
		}
		retired = len(pending) + len(claimed)
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("supersede pending reports for %s: %w", sessionID, err)
	}
	return retired, nil
}

// FailReportBatchTerminally retires the claimed batch holding token as stale
// with the journal cause the caller's branch names (the coordinator decides
// from the real condition, not from re-parsing the reason text) and the raw
// reason — the delivery has no future attempt: the target held the batch text
// in its message queue (fork issue #205), so retrying would re-append the same
// content forever, or the project was archived (fork issue #208) and its
// report recipient can never exist again. Rows are fenced by the claim token
// like the ack path; a zero count means the claim was lost.
func (s *Store) FailReportBatchTerminally(ctx context.Context, projectID domain.ProjectID, token, cause, lastError string) (int, error) {
	if projectID == "" || token == "" || cause == "" || lastError == "" {
		return 0, domain.ErrInvalidReport
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var rows []gen.Delivery
	err := s.inTx(ctx, "fail queued project report batch", func(q *gen.Queries) error {
		var err error
		rows, err = q.FailClaimedReportBatch(ctx, gen.FailClaimedReportBatchParams{
			ProjectID: string(projectID), ClaimToken: token, LastError: lastError,
		})
		if err != nil {
			return err
		}
		return journalDeliveryEvents(ctx, q, rows,
			string(domain.ReportClaimed), string(domain.ReportStale), cause, lastError, time.Now().UTC())
	})
	if err != nil {
		return 0, fmt.Errorf("fail queued project report batch: %w", err)
	}
	return len(rows), nil
}

// ExpireStaleReportDeliveries is the delivery ledger's terminal expiry: report
// rows created before the cutoff that are still pending stop retrying forever
// and become stale — readable in projections, never claimed again. Claims held
// by an in-flight attempt are untouched: that attempt's own cycle fences them.
func (s *Store) ExpireStaleReportDeliveries(ctx context.Context, cutoff time.Time) (int, error) {
	if cutoff.IsZero() {
		return 0, domain.ErrInvalidReport
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var rows []gen.Delivery
	err := s.inTx(ctx, "expire stale report deliveries", func(q *gen.Queries) error {
		var err error
		rows, err = q.ExpireStalePendingReports(ctx, cutoff)
		if err != nil {
			return err
		}
		return journalDeliveryEvents(ctx, q, rows,
			string(domain.ReportPending), string(domain.ReportStale), domain.DeliveryEventExpired, "", time.Now().UTC())
	})
	if err != nil {
		return 0, fmt.Errorf("expire stale report deliveries: %w", err)
	}
	return len(rows), nil
}

// ListPendingDeliveryProjects returns every project currently holding unread
// report rows, once each — the coordinator's pull drain pass input. The rows
// themselves are loaded by the claim.
func (s *Store) ListPendingDeliveryProjects(ctx context.Context) ([]domain.ProjectID, error) {
	ids, err := s.qr.ListPendingDeliveryProjects(ctx)
	if err != nil {
		return nil, fmt.Errorf("list pending delivery projects: %w", err)
	}
	out := make([]domain.ProjectID, len(ids))
	for i, id := range ids {
		out[i] = domain.ProjectID(id)
	}
	return out, nil
}

// RequeueClaimedReports atomically recovers claims owned by a prior daemon process.
func (s *Store) RequeueClaimedReports(ctx context.Context) (int64, error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	var rows []gen.Delivery
	err := s.inTx(ctx, "requeue claimed reports", func(q *gen.Queries) error {
		var err error
		rows, err = q.RequeueClaimedReports(ctx)
		if err != nil {
			return err
		}
		return journalDeliveryEvents(ctx, q, rows,
			string(domain.ReportClaimed), string(domain.ReportPending), domain.DeliveryEventRestartRequeue, "delivery claim recovered after daemon restart", time.Now().UTC())
	})
	if err != nil {
		return 0, fmt.Errorf("requeue claimed reports: %w", err)
	}
	return int64(len(rows)), nil
}

func (s *Store) reportWithOutputs(ctx context.Context, row gen.Delivery) (domain.ReportRecord, error) {
	outputs, err := s.qr.ListReportOutputs(ctx, row.ID)
	if err != nil {
		return domain.ReportRecord{}, fmt.Errorf("list report %s outputs: %w", row.ID, err)
	}
	rec := reportFromGen(row)
	rec.Outputs = make([]domain.ReportOutput, len(outputs))
	for i, output := range outputs {
		rec.Outputs[i] = domain.ReportOutput{Kind: domain.ReportOutputKind(output.Kind), Reference: output.Reference, Label: output.Label}
	}
	return rec, nil
}

func (s *Store) reportsWithOutputs(ctx context.Context, rows []gen.Delivery) ([]domain.ReportRecord, error) {
	out := make([]domain.ReportRecord, 0, len(rows))
	for _, row := range rows {
		rec, err := s.reportWithOutputs(ctx, row)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, nil
}

func orderedReportRows(rows []gen.Delivery) []gen.Delivery {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].CreatedAt.Equal(rows[j].CreatedAt) {
			return rows[i].ID < rows[j].ID
		}
		return rows[i].CreatedAt.Before(rows[j].CreatedAt)
	})
	return rows
}

func reportFromGen(r gen.Delivery) domain.ReportRecord {
	state := r.State
	if r.WorkerClaim != "" {
		state = r.WorkerClaim
	}
	return domain.ReportRecord{
		WaitCondition: r.WaitCondition, WaitUntil: timeFromNull(r.WaitUntil),
		RecipientSessionID: domain.SessionID(r.RecipientSessionID.String),
		ID:                 r.ID, SessionID: domain.SessionID(r.SessionID), ProjectID: domain.ProjectID(r.ProjectID),
		State: domain.ReportState(state), Note: r.Note, Message: r.Message, CreatedAt: r.CreatedAt,
		DeliveryState: domain.ReportDeliveryState(r.DeliveryState), AvailableAt: r.AvailableAt,
		SettlementDeadline: timeFromNull(r.SettlementDeadline), RepeatCount: r.RepeatCount,
		ClaimToken: r.ClaimToken, ClaimedAt: timeFromNull(r.ClaimedAt), DeliveryAttempts: r.DeliveryAttempts,
		AcknowledgedAt: timeFromNull(r.AcknowledgedAt), EmittedAt: timeFromNull(r.EmittedAt),
		LastError:       r.LastError,
		DeliveryBatchID: r.DeliveryBatchID,
	}
}

// ListStuckDeliveryCandidates returns the read-only visibility sweep's rows
// (fork issue #211): pending report deliveries past the stuck threshold plus
// every terminal stale row. Outputs are not loaded: grouping needs only the
// delivery facts, and the sweep runs every cycle. Rows are ordered by project,
// created_at, id so a group's first row is its oldest delivery.
func (s *Store) ListStuckDeliveryCandidates(ctx context.Context, minAttempts int64, ageCutoff time.Time) ([]domain.ReportRecord, error) {
	rows, err := s.qr.ListStuckDeliveryCandidates(ctx, gen.ListStuckDeliveryCandidatesParams{
		MinAttempts: minAttempts,
		AgeCutoff:   ageCutoff,
	})
	if err != nil {
		return nil, fmt.Errorf("list stuck delivery candidates: %w", err)
	}
	out := make([]domain.ReportRecord, len(rows))
	for i, row := range rows {
		out[i] = domain.ReportRecord{
			ID: row.ID, SessionID: domain.SessionID(row.SessionID), ProjectID: domain.ProjectID(row.ProjectID),
			DeliveryState: domain.ReportDeliveryState(row.DeliveryState), DeliveryAttempts: row.DeliveryAttempts,
			CreatedAt: row.CreatedAt, LastError: row.LastError,
		}
	}
	return out, nil
}

// journalDeliveryEvents appends one journal row per transitioned delivery.
// Callers run it inside the same transaction as the ledger transition, so a
// journal failure rolls the transition back: no ledger state change can
// escape its journal entry.
func journalDeliveryEvents(ctx context.Context, q *gen.Queries, rows []gen.Delivery, fromState, toState, cause, reason string, at time.Time) error {
	for _, row := range rows {
		if err := q.InsertDeliveryEvent(ctx, gen.InsertDeliveryEventParams{
			DeliveryID: row.ID, SessionID: row.SessionID, ProjectID: row.ProjectID,
			FromState: fromState, ToState: toState, Cause: cause, Reason: reason, CreatedAt: at,
		}); err != nil {
			return fmt.Errorf("journal %s event for delivery %s: %w", cause, row.ID, err)
		}
	}
	return nil
}

func deliveryEventFromGen(r gen.DeliveryEvent) domain.DeliveryEvent {
	return domain.DeliveryEvent{
		ID: r.ID, DeliveryID: r.DeliveryID, SessionID: domain.SessionID(r.SessionID),
		ProjectID: domain.ProjectID(r.ProjectID), FromState: r.FromState, ToState: r.ToState,
		Cause: r.Cause, Reason: r.Reason, CreatedAt: r.CreatedAt,
	}
}

// ListDeliveryEventsByDelivery returns a delivery's full journal chain in id
// order — the audit record of its fate (fork issue #242).
func (s *Store) ListDeliveryEventsByDelivery(ctx context.Context, id string) ([]domain.DeliveryEvent, error) {
	rows, err := s.qr.ListDeliveryEventsByDelivery(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("list delivery events for %s: %w", id, err)
	}
	events := make([]domain.DeliveryEvent, len(rows))
	for i, row := range rows {
		events[i] = deliveryEventFromGen(row)
	}
	return events, nil
}

// ListDeliveryEventsSince returns journal events created at or after since
// (zero time reads everything), in id order. This is the metrics read path.
func (s *Store) ListDeliveryEventsSince(ctx context.Context, since time.Time) ([]domain.DeliveryEvent, error) {
	rows, err := s.qr.ListDeliveryEventsSince(ctx, since)
	if err != nil {
		return nil, fmt.Errorf("list delivery events since %v: %w", since, err)
	}
	events := make([]domain.DeliveryEvent, len(rows))
	for i, row := range rows {
		events[i] = deliveryEventFromGen(row)
	}
	return events, nil
}

// ListProgressReports returns checkpoint notes without unrelated output payloads.
func (s *Store) ListProgressReports(ctx context.Context) ([]domain.ReportRecord, error) {
	rows, err := s.qr.ListProgressReports(ctx)
	if err != nil {
		return nil, err
	}
	reports := make([]domain.ReportRecord, len(rows))
	for i, r := range rows {
		reports[i] = reportFromGen(r)
	}
	return reports, nil
}
