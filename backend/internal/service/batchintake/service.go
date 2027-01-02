// Package batchintake is the daemon-owned entry for durable batch spawn
// intake: it accepts a validated plan, acknowledges it from the durable store,
// and drains the queue one task at a time through the existing session spawn
// boundary. A paused worker retains its claim and the actual dispatch slot.
// Independent pending-only holds can be skipped without releasing a live
// worker. Only a durable done report settles a claim. Enqueue, wait changes,
// reports and restart recovery wake the drain.
package batchintake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const (
	spawnLease     = 2 * time.Minute
	maxPromptRunes = 16384
)

// SessionStore is the durable fact surface the drain observes: a task's
// successful outcome is its linked session's persisted done report, never the
// spawn ack and never a bare terminated flag.
type SessionStore interface {
	GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error)
	ListPendingInteractions(context.Context, []domain.SessionID) (map[domain.SessionID][]domain.WorkerWait, error)
	ListReportsBySession(context.Context, domain.SessionID) ([]domain.ReportRecord, error)
}

// Store is the durable intake surface the service needs. It is deliberately
// narrower than the SQLite store so focused tests can back it with a cloned
// temporary database or a fake.
type Store interface {
	SessionStore
	GetProject(context.Context, string) (domain.ProjectRecord, bool, error)
	EnqueueBatchIntake(context.Context, []domain.BatchIntakeItem) ([]domain.BatchIntakeItem, error)
	GetBatchIntakeItem(context.Context, domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error)
	GetBatchIntakeItemByClientRequest(context.Context, string) (domain.BatchIntakeItem, bool, error)
	ReserveBatchIntakeItem(context.Context, string, time.Time, time.Time, func([]domain.BatchIntakeItem) domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error)
	ClaimNextBatchIntakeItemIfIdle(context.Context, time.Time, time.Time, ...domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error)
	MarkBatchIntakeItemStarted(context.Context, domain.BatchIntakeItemID, int64, domain.SessionID, time.Time) (bool, error)
	CompleteLinkedBatchIntakeItem(context.Context, domain.BatchIntakeItemID, int64, domain.SessionID, time.Time) (bool, error)
	FailBatchIntakeItem(context.Context, domain.BatchIntakeItemID, int64, string, time.Time) (bool, error)
	ReleaseBatchIntakeItem(context.Context, domain.BatchIntakeItemID, int64, string, time.Time) (bool, error)
	ReleaseUnstartedBatchIntakeItemLeases(context.Context, string, time.Time) (int64, error)
	ListClaimedBatchIntakeItemsWithSession(context.Context) ([]domain.BatchIntakeItem, error)
	ListBatchIntakeItems(context.Context, string) ([]domain.BatchIntakeItem, error)
}

// Spawner is the existing user-facing session launch boundary.
type Spawner interface {
	Spawn(context.Context, ports.SpawnConfig) (domain.Session, int, int, error)
}

// Deps wires the service to durable storage and the session spawn boundary.
type Deps struct {
	DeliveryWaits func(context.Context, domain.SessionRecord) ([]domain.WorkerWait, error)
	Store         Store
	Spawner       Spawner
	NewID         func() string
	Logger        *slog.Logger
	// HostID is this daemon's stable identity; HostRole the environment it
	// explicitly serves. An item whose plan names authorized hosts that
	// exclude this host, or implementation work on a QA-only host, stays
	// pending with a reason instead of dispatching — never failed, never
	// re-routed to another host.
	HostID   string
	HostRole domain.HostRole
}

// Service is the batch intake entrypoint.
type Service struct {
	deliveryWaits func(context.Context, domain.SessionRecord) ([]domain.WorkerWait, error)
	store         Store
	spawner       Spawner
	newID         func() string
	log           *slog.Logger
	hostID        string
	hostRole      domain.HostRole

	kick chan struct{}
}

// New constructs the entrypoint. The returned service owns one drain
// goroutine bound to ctx; Kick hands it work without blocking the caller.
func New(ctx context.Context, deps Deps) *Service {
	newID := deps.NewID
	if newID == nil {
		newID = randomID
	}
	s := &Service{
		deliveryWaits: deps.DeliveryWaits,
		store:         deps.Store,
		spawner:       deps.Spawner,
		newID:         newID,
		log:           deps.Logger,
		hostID:        deps.HostID,
		hostRole:      deps.HostRole,
		kick:          make(chan struct{}, 1),
	}
	go s.loop(ctx)
	return s
}

// Enqueue durably accepts a validated plan and returns the durable rows. A
// re-submitted client request id resolves to the existing row instead of
// creating a second item; a plan mixing replays of one batch with new items
// under another batch id is rejected atomically before anything persists, so
// a successful ack always describes one coherent batch identity. Acceptance
// means queued, not dispatched, and never a terminal outcome.
func (s *Service) Enqueue(ctx context.Context, batchID string, items []domain.BatchIntakeItem) ([]domain.BatchIntakeItem, error) {
	if len(items) == 0 {
		return nil, apierr.Invalid("batch_plan_empty", "batch plan must carry at least one item", nil)
	}
	project, ok, err := s.store.GetProject(ctx, string(items[0].ProjectID))
	if err != nil {
		return nil, apierr.Internal("BATCH_ENQUEUE_FAILED", "Failed to create batch")
	}
	if !ok || !project.ArchivedAt.IsZero() {
		return nil, apierr.NotFound("PROJECT_NOT_FOUND", "Unknown project")
	}
	now := time.Now().UTC()
	seenIDs := map[domain.BatchIntakeItemID]bool{}
	seenRequests := map[string]bool{}
	rows := make([]domain.BatchIntakeItem, 0, len(items))
	existing := make([]domain.BatchIntakeItem, 0, len(items))
	for i, item := range items {
		if item.Prompt == "" {
			return nil, apierr.Invalid("batch_item_invalid", fmt.Sprintf("item %d must carry a prompt", i+1), nil)
		}
		if utf8.RuneCountInString(item.Prompt) > maxPromptRunes {
			return nil, apierr.Invalid("batch_item_invalid", fmt.Sprintf("item %d prompt exceeds %d characters", i+1, maxPromptRunes), nil)
		}
		if item.SpawnClientRequestID == "" {
			return nil, apierr.Invalid("batch_item_invalid", fmt.Sprintf("item %d must carry a spawnClientRequestId", i+1), nil)
		}
		if item.ID != "" && seenIDs[item.ID] {
			return nil, apierr.Conflict("batch_item_id_exists", fmt.Sprintf("item id %s repeats in the plan", item.ID), nil)
		}
		if item.ID != "" {
			if row, exists, err := s.store.GetBatchIntakeItem(ctx, item.ID); err != nil {
				return nil, apierr.Internal("BATCH_ENQUEUE_FAILED", "Failed to create batch")
			} else if exists && row.SpawnClientRequestID != item.SpawnClientRequestID {
				return nil, apierr.Conflict("batch_item_id_exists", fmt.Sprintf("item id %s already exists in batch %s", item.ID, row.BatchID), nil)
			}
			seenIDs[item.ID] = true
		}
		if seenRequests[item.SpawnClientRequestID] {
			return nil, apierr.Conflict("batch_client_request_exists", fmt.Sprintf("client request id %s repeats in the plan", item.SpawnClientRequestID), nil)
		}
		seenRequests[item.SpawnClientRequestID] = true
		if row, exists, err := s.store.GetBatchIntakeItemByClientRequest(ctx, item.SpawnClientRequestID); err != nil {
			return nil, apierr.Internal("BATCH_ENQUEUE_FAILED", "Failed to create batch")
		} else if exists {
			existing = append(existing, row)
		}
		row := item
		row.ID = item.ID
		row.Status = domain.BatchIntakePending
		// These lifecycle fields belong to the daemon, never the submitted plan.
		row.SessionID = nil
		row.AttemptCount = 0
		row.ClaimedAt = nil
		row.LeaseExpiresAt = nil
		row.FinishedAt = nil
		row.ErrorMessage = ""
		row.CreatedAt = now
		row.UpdatedAt = now
		rows = append(rows, row)
	}
	if len(existing) > 0 {
		batch := existing[0].BatchID
		for _, row := range existing[1:] {
			if row.BatchID != batch {
				return nil, apierr.Conflict("batch_replay_cross_batch", "replayed client request ids span multiple batches", nil)
			}
		}
		if batchID != "" && batchID != batch {
			return nil, apierr.Conflict("batch_replay_batch_mismatch", fmt.Sprintf("replayed client request ids belong to batch %s", batch), nil)
		}
		batchID = batch
	}
	if batchID == "" {
		batchID = "batch-" + s.newID()
	}
	for i := range rows {
		rows[i].BatchID = batchID
		rows[i].ProjectID = items[i].ProjectID
		if rows[i].ID == "" {
			rows[i].ID = domain.BatchIntakeItemID(fmt.Sprintf("%s-item-%d", batchID, i+1))
		}
	}
	// Validate the full approved graph, including immutable prior rows on a
	// replay, before persisting any item of this submission.
	prior, err := s.store.ListBatchIntakeItems(ctx, batchID)
	if err != nil {
		return nil, apierr.Internal("BATCH_ENQUEUE_FAILED", "Failed to verify batch dependencies")
	}
	byRequest := make(map[string]bool, len(prior))
	for _, row := range prior {
		byRequest[row.SpawnClientRequestID] = true
	}
	graph := append([]domain.BatchIntakeItem(nil), prior...)
	for _, row := range rows {
		if !byRequest[row.SpawnClientRequestID] {
			graph = append(graph, row)
		}
	}
	if _, err := dependencyOrder(graph); err != nil {
		return nil, apierr.Invalid("batch_dependency_invalid", err.Error(), nil)
	}
	stored, err := s.store.EnqueueBatchIntake(ctx, rows)
	if err != nil {
		return nil, err
	}
	s.Kick()
	return stored, nil
}

// Status reads one batch's durable rows. Batch status is never stored; the
// per-status counts are derived from these rows by the read surface.
func (s *Service) Status(ctx context.Context, batchID string) ([]domain.BatchIntakeItem, error) {
	return s.store.ListBatchIntakeItems(ctx, batchID)
}

// Recover returns claims that never produced a session to pending and resumes
// the queue. A claim holding a session is left alone — its slot is still
// observable through the session's durable record. Re-dispatch is safe either
// way: each item spawns under its durable client request id, so the session
// manager replays the already-created session instead of launching a duplicate.
func (s *Service) Recover(ctx context.Context) {
	if released, err := s.store.ReleaseUnstartedBatchIntakeItemLeases(ctx, "Recovered orphaned spawn ack after restart", time.Now().UTC()); err != nil {
		s.warn("batch intake recovery failed", "err", err)
	} else if released > 0 {
		s.info("batch intake recovered orphaned spawn acks", "released", released)
	}
	s.Kick()
}

// Kick asks the drain goroutine to run one pass. It never blocks the caller
// and never starts a second drain: the queue executes one task at a time.
func (s *Service) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

func (s *Service) loop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
		}
		s.drainPass(ctx)
	}
}

// drainPass runs while work can progress: it resolves the running slot's
// outcome from durable session facts, and claims and dispatches the next item
// while the actual single dispatch slot is free. A visible wait is not
// proof that background effects or provider/account capacity have stopped.
// A paused worker keeps its lease, resources and slot until actual admission
// capacity is available. Only a done report settles it.
func (s *Service) drainPass(ctx context.Context) {
	var skipped []domain.BatchIntakeItemID
	for ctx.Err() == nil {
		now := time.Now().UTC()
		running, err := s.store.ListClaimedBatchIntakeItemsWithSession(ctx)
		if err != nil {
			s.warn("batch intake slot read failed", "err", err)
			return
		}
		busy := false
		var reserved []reservation
		for _, item := range running {
			reports, err := s.store.ListReportsBySession(ctx, *item.SessionID)
			if err != nil {
				s.warn("batch intake report read failed", "item", string(item.ID), "err", err)
				if s.retryLinkedSettlement(ctx, item) {
					continue
				}
				return
			}
			done := false
			for _, report := range reports {
				if report.State == domain.ReportDone {
					done = true
					break
				}
			}
			if done {
				if applied, err := s.store.CompleteLinkedBatchIntakeItem(ctx, item.ID, item.AttemptCount, *item.SessionID, now); err != nil || !applied {
					s.warn("batch intake complete failed", "item", string(item.ID), "err", err)
					if s.retryLinkedSettlement(ctx, item) {
						continue
					}
					return
				}
				continue
			}
			rec, ok, err := s.store.GetSession(ctx, *item.SessionID)
			if err != nil {
				s.warn("batch intake session read failed", "err", err)
				return
			}
			if !ok {
				_, _ = s.store.ReleaseBatchIntakeItem(ctx, item.ID, item.AttemptCount, "linked session missing; re-dispatch will replay the client request id", now)
				return
			}
			if !s.paused(ctx, rec) {
				busy = true
				continue
			}
			// The actual held claim, not its nominal plan labels, reserves a slot.
			reserved = append(reserved, reservation{})
		}
		if busy || resourceHeld(nil, reserved) {
			// Do not claim/release other rows while a live waiting worker owns
			// the only proven slot. #555 must supply actual capacity first.
			return
		}
		item, ok, err := s.store.ClaimNextBatchIntakeItemIfIdle(ctx, now, now.Add(spawnLease), skipped...)
		if err != nil {
			s.warn("batch intake claim failed", "err", err)
			return
		}
		if !ok {
			return
		}
		reason, hold := s.routingHold(item)
		receipt := ""
		if hold && s.hostRole.WithDefault() != domain.HostRoleQAOnly {
			receipt = predispatchRouteReceipt
		}
		if !hold && !s.dependenciesConfirmed(ctx, item) {
			reason = "waiting on unconfirmed dependency"
			receipt = predispatchDependencyReceipt
		}
		if reason == "" && resourceHeld(item.Plan, reserved) {
			reason = "waiting on an unknown worker outcome"
		}
		if reason != "" {
			// A fixed daemon-written receipt establishes that an earlier claim
			// never reached Spawn. Unknown or possibly dispatched claims hold
			// the pass instead of freeing resources on a nominal plan.
			skip := receipt != "" && predispatchUnstarted(item)
			if skip {
				reason = receipt
			}
			released, err := s.store.ReleaseBatchIntakeItem(ctx, item.ID, item.AttemptCount, reason, now)
			if err != nil || !released || !skip {
				return
			}
			skipped = append(skipped, item.ID)
			continue
		}
		if !s.dispatch(ctx, item, now) {
			return
		}
	}
}

// retryLinkedSettlement rechecks only the already linked claim which failed
// while reading its reports or settling its completion. A wake is not spawn
// authority: retry neither unlinked claims nor launch, release or link calls.
// The single drain remains the owner; an exact settled row can resume its
// ordinary queue pass, while a changed or unknown identity cannot.
func (s *Service) retryLinkedSettlement(ctx context.Context, item domain.BatchIntakeItem) bool {
	if item.SessionID == nil {
		return false
	}
	sessionID := *item.SessionID
	for delay := time.Second; ; delay = min(delay*2, 30*time.Second) {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
		if ctx.Err() != nil {
			return false
		}
		current, found, err := s.store.GetBatchIntakeItem(ctx, item.ID)
		if err != nil {
			continue
		}
		if !found || current.ID != item.ID || current.BatchID != item.BatchID ||
			current.ProjectID != item.ProjectID || current.SpawnClientRequestID != item.SpawnClientRequestID ||
			current.AttemptCount != item.AttemptCount || current.SessionID == nil || *current.SessionID != sessionID ||
			(current.Status != domain.BatchIntakeClaimed && current.Status != domain.BatchIntakeDone) {
			return false
		}
		reports, err := s.store.ListReportsBySession(ctx, sessionID)
		if err != nil {
			continue
		}
		if !slices.ContainsFunc(reports, func(r domain.ReportRecord) bool {
			return r.State == domain.ReportDone && r.SessionID == sessionID && r.ProjectID == item.ProjectID
		}) || ctx.Err() != nil {
			return false
		}
		// A refused or lost response might have committed. Only the exact
		// durable completion is a valid readback, not a second spawn.
		if current.Status == domain.BatchIntakeDone {
			return true
		}
		applied, err := s.store.CompleteLinkedBatchIntakeItem(ctx, item.ID, item.AttemptCount, sessionID, time.Now().UTC())
		if err == nil && applied {
			return true
		}
	}
}

// Never infer a pause from a quiet process, a PR label or a failed read.
func (s *Service) paused(ctx context.Context, rec domain.SessionRecord) bool {
	if rec.IsTerminated || rec.HibernatedAt != nil || rec.Kind != domain.KindWorker {
		return false
	}
	if rec.Activity.State == domain.ActivityIdle && s.deliveryWaits != nil {
		waits, err := s.deliveryWaits(ctx, rec)
		if err == nil && len(waits) > 0 {
			return true
		}
	}
	if rec.Mode == domain.SessionModeChat {
		if rec.Activity.State != domain.ActivityActive && rec.Activity.State != domain.ActivityIdle {
			return false
		}
		pending, err := s.store.ListPendingInteractions(ctx, []domain.SessionID{rec.ID})
		return err == nil && len(pending[rec.ID]) != 0
	}
	_, ok := rec.ActivityWait()
	return ok
}

// Each entry represents a live claimed worker; its nominal plan is
// deliberately not accepted as a proof of independent resources.
type reservation struct{}

// A paused claim retains the actual single slot even with apparently
// different nominal worktrees, repositories or accounts. Future bound
// capacity/ownership receipts, not an idle label, may change that decision.
func resourceHeld(next *domain.BatchIntakePlanFacts, held []reservation) bool {
	return (next != nil && next.UnknownOutcome) || len(held) != 0
}

// These exact lifecycle receipts are emitted only by this drain before
// dispatch. They are not inferred from arbitrary error-message substrings,
// and a submitted item cannot supply them through Enqueue.
const (
	predispatchRouteReceipt      = "waiting for an authorized host (not dispatched)"
	predispatchDependencyReceipt = "waiting on unconfirmed dependency (not dispatched)"
)

func predispatchUnstarted(item domain.BatchIntakeItem) bool {
	if item.SessionID != nil || (item.Plan != nil && item.Plan.UnknownOutcome) {
		return false
	}
	return item.AttemptCount == 1 || (item.AttemptCount > 1 &&
		(item.ErrorMessage == predispatchRouteReceipt || item.ErrorMessage == predispatchDependencyReceipt))
}

// routingHold reports why an item must not dispatch on this host. A QA-only
// host serves explicitly assigned QA spawns, not the batch queue; the plan's
// authorized hosts decide where an individual item may run. An item that
// passes here can still be refused by the spawn boundary — that refusal fails
// the item, this one deliberately does not: waiting for the right host is
// queue state, not a task failure.
func (s *Service) routingHold(item domain.BatchIntakeItem) (string, bool) {
	if s.hostRole.WithDefault() == domain.HostRoleQAOnly {
		return "host is QA-only; batch tasks wait for the working host", true
	}
	if item.Plan == nil || len(item.Plan.AllowedHosts) == 0 {
		return "", false
	}
	if !slices.Contains(item.Plan.AllowedHosts, s.hostID) {
		return fmt.Sprintf("waiting for an authorized host: %q is not in the plan's allowed hosts", s.hostID), true
	}
	return "", false
}

// dispatch runs one item through the existing spawn boundary and links the
// spawned session to the claim. The item stays claimed — started, never done.
// It reports false when the pass should stop (transient refusal or shutdown).
func (s *Service) dispatch(ctx context.Context, item domain.BatchIntakeItem, now time.Time) bool {
	if s.spawner == nil {
		_, _ = s.store.FailBatchIntakeItem(ctx, item.ID, item.AttemptCount, "session spawner is unavailable", now)
		return false
	}
	cfg := ports.SpawnConfig{
		ProjectID:         item.ProjectID,
		Kind:              domain.KindWorker,
		Prompt:            item.Prompt,
		DisplayName:       string(item.ID),
		ClientRequestID:   item.SpawnClientRequestID,
		ClientRequestHash: "v1:" + item.SpawnClientRequestID,
	}
	if item.Plan != nil {
		if item.Plan.Harness != "" {
			cfg.Harness = domain.AgentHarness(item.Plan.Harness)
		}
		// Use the existing issue admission lock and durable owner check.
		// Client request identity alone cannot deduplicate different requests
		// for the same issue.
		cfg.IssueID = domain.IssueID(item.Plan.SpawnIssue)
	}
	session, _, _, spawnErr := s.spawner.Spawn(ctx, cfg)
	if spawnErr == nil {
		linked, err := s.store.MarkBatchIntakeItemStarted(ctx, item.ID, item.AttemptCount, session.ID, now)
		if err != nil || !linked {
			// Fail closed: the durable link is the proof this item owns the
			// slot. Without it the item is an unsettled ack claim — release it
			// with the reason and stop the pass so no next task starts until a
			// later kick re-dispatches this one first. The replay is
			// duplicate-safe through the client request id, never an
			// unproven second instance.
			s.warn("batch intake start link failed", "item", string(item.ID), "err", err)
			_, _ = s.store.ReleaseBatchIntakeItem(ctx, item.ID, item.AttemptCount,
				"spawn ack not durably linked; re-dispatch will replay the client request id", now)
			return false
		}
		return true
	}
	// The stored reason is returned by both status and replay. Launcher
	// errors can echo prompts or private arguments, even in a short prefix.
	var apiErr *apierr.Error
	reason := "spawn unconfirmed, pending retry"
	permanent := false
	if errors.As(spawnErr, &apiErr) {
		switch apiErr.Kind {
		case apierr.KindInvalid:
			permanent = true
			reason = "spawn rejected: invalid request"
		case apierr.KindNotFound:
			permanent = true
			reason = "spawn rejected: resource not found"
		case apierr.KindTooManyRequests:
			reason = "spawn rate limited, pending retry"
		case apierr.KindConflict:
			if apiErr.Code == "SPAWN_ISSUE_ALREADY_OWNED" || apiErr.Code == "SPAWN_ISSUE_ROLE_CONFLICT" {
				permanent = true
				reason = "spawn rejected: issue already owned"
			}
		}
	}
	if permanent {
		if applied, err := s.store.FailBatchIntakeItem(ctx, item.ID, item.AttemptCount, reason, now); err != nil || !applied {
			s.warn("batch intake fail not settled", "item", string(item.ID), "err", err)
			return false
		}
		return true
	}
	if _, err := s.store.ReleaseBatchIntakeItem(ctx, item.ID, item.AttemptCount, reason, now); err != nil {
		s.warn("batch intake release failed", "item", string(item.ID), "err", err)
	}
	return false
}

func randomID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func (s *Service) info(msg string, args ...any) {
	if s.log != nil {
		s.log.Info(msg, args...)
	}
}

func (s *Service) warn(msg string, args ...any) {
	if s.log != nil {
		s.log.Warn(msg, args...)
	}
}
