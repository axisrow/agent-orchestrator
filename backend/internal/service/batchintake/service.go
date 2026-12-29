// Package batchintake is the daemon-owned entry for durable batch spawn
// intake: it accepts a validated plan, acknowledges it from the durable store,
// and drains the queue one dispatch at a time through the existing session
// spawn boundary. It owns no schedule of its own; every pass is driven by an
// explicit Kick from the API entry or a Recover after daemon restart.
package batchintake

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const (
	spawnLease       = 2 * time.Minute
	maxItemErrorByte = 512
)

// Store is the durable intake surface the service needs. It is deliberately
// narrower than the SQLite store so focused tests can back it with a cloned
// temporary database or a fake.
type Store interface {
	EnqueueBatchIntake(context.Context, []domain.BatchIntakeItem) ([]domain.BatchIntakeItem, error)
	ClaimNextBatchIntakeItem(context.Context, time.Time, time.Time) (domain.BatchIntakeItem, bool, error)
	CompleteBatchIntakeItem(context.Context, domain.BatchIntakeItemID, int64, domain.SessionID, time.Time) (bool, error)
	FailBatchIntakeItem(context.Context, domain.BatchIntakeItemID, int64, string, time.Time) (bool, error)
	ReleaseExpiredBatchIntakeItemLeases(context.Context, string, time.Time) (int64, error)
	ReleaseBatchIntakeItem(context.Context, domain.BatchIntakeItemID, int64, string, time.Time) (bool, error)
	ReleaseAllBatchIntakeItemLeases(context.Context, string, time.Time) (int64, error)
	ListBatchIntakeItems(context.Context, string) ([]domain.BatchIntakeItem, error)
}

// Spawner is the existing user-facing session launch boundary.
type Spawner interface {
	Spawn(context.Context, ports.SpawnConfig) (domain.Session, int, int, error)
}

// Deps wires the service to durable storage and the session spawn boundary.
type Deps struct {
	Store   Store
	Spawner Spawner
	NewID   func() string
	Logger  *slog.Logger
}

// Service is the batch intake entrypoint.
type Service struct {
	store   Store
	spawner Spawner
	newID   func() string
	log     *slog.Logger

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
		store:   deps.Store,
		spawner: deps.Spawner,
		newID:   newID,
		log:     deps.Logger,
		kick:    make(chan struct{}, 1),
	}

	go s.loop(ctx)
	return s
}

// Enqueue durably accepts a validated plan and returns the durable rows. A
// re-submitted client request id resolves to the existing row instead of
// creating a second item. Acceptance means queued, not dispatched.
func (s *Service) Enqueue(ctx context.Context, batchID string, items []domain.BatchIntakeItem) ([]domain.BatchIntakeItem, error) {
	if len(items) == 0 {
		return nil, apierr.Invalid("batch_plan_empty", "batch plan must carry at least one item", nil)
	}
	if batchID == "" {
		batchID = "batch-" + s.newID()
	}
	now := time.Now().UTC()
	rows := make([]domain.BatchIntakeItem, 0, len(items))
	for i, item := range items {
		if item.Prompt == "" {
			return nil, apierr.Invalid("batch_item_invalid", fmt.Sprintf("item %d must carry a prompt", i+1), nil)
		}
		if item.SpawnClientRequestID == "" {
			return nil, apierr.Invalid("batch_item_invalid", fmt.Sprintf("item %d must carry a spawnClientRequestId", i+1), nil)
		}
		row := item
		row.BatchID = batchID
		row.ID = domain.BatchIntakeItemID(item.ID)
		if row.ID == "" {
			row.ID = domain.BatchIntakeItemID(fmt.Sprintf("%s-item-%d", batchID, i+1))
		}
		row.ProjectID = item.ProjectID
		if row.ProjectID == "" {
			return nil, apierr.Invalid("batch_item_invalid", fmt.Sprintf("item %d must carry a projectId", i+1), nil)
		}
		row.Status = domain.BatchIntakePending
		row.CreatedAt = now
		row.UpdatedAt = now
		rows = append(rows, row)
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

// Recover returns claims orphaned by a daemon restart to pending and resumes
// the queue. Re-dispatch is safe: each item spawns under its durable client
// request id, so the session manager replays the already-created session
// instead of launching a duplicate.
func (s *Service) Recover(ctx context.Context) {
	if released, err := s.store.ReleaseAllBatchIntakeItemLeases(ctx, "Recovered orphaned batch claim after restart", time.Now().UTC()); err != nil {
		s.warn("batch intake recovery failed", "err", err)
	} else if released > 0 {
		s.info("batch intake recovered orphaned claims", "released", released)
	}
	s.Kick()
}

// Kick asks the drain goroutine to run one pass. It never blocks the caller
// and never starts a second drain: the queue executes one dispatch at a time.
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

// drainPass claims and dispatches until the queue is empty or one item asks
// for a later pass. A transient refusal releases its item back to pending and
// stops the pass instead of spinning.
func (s *Service) drainPass(ctx context.Context) {
	for ctx.Err() == nil {
		now := time.Now().UTC()
		item, ok, err := s.store.ClaimNextBatchIntakeItem(ctx, now, now.Add(spawnLease))
		if err != nil {
			s.warn("batch intake claim failed", "err", err)
			return
		}
		if !ok {
			return
		}
		if !s.dispatch(ctx, item, now) {
			return
		}
	}
}

// dispatch runs one item through the existing spawn boundary and records its
// durable result. It reports false when the pass should stop (transient
// refusal or daemon shutdown).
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
	if item.Plan != nil && item.Plan.Harness != "" {
		cfg.Harness = domain.AgentHarness(item.Plan.Harness)
	}
	session, _, _, spawnErr := s.spawner.Spawn(ctx, cfg)
	if spawnErr == nil {
		if _, err := s.store.CompleteBatchIntakeItem(ctx, item.ID, item.AttemptCount, session.ID, now); err != nil {
			s.warn("batch intake complete failed", "item", string(item.ID), "err", err)
		}
		return true
	}
	var apiErr *apierr.Error
	permanent := errors.As(spawnErr, &apiErr) && (apiErr.Kind == apierr.KindInvalid || apiErr.Kind == apierr.KindNotFound)
	if permanent {
		if _, err := s.store.FailBatchIntakeItem(ctx, item.ID, item.AttemptCount, shortError(spawnErr), now); err != nil {
			s.warn("batch intake fail failed", "item", string(item.ID), "err", err)
		}
		return true
	}
	if _, err := s.store.ReleaseBatchIntakeItem(ctx, item.ID, item.AttemptCount, shortError(spawnErr), now); err != nil {
		s.warn("batch intake release failed", "item", string(item.ID), "err", err)
	}
	return false
}

func shortError(err error) string {
	message := err.Error()
	if len(message) > maxItemErrorByte {
		message = message[:maxItemErrorByte]
	}
	return message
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
