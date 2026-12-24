package review

import (
	"context"
	"log/slog"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// Durable redelivery of terminal review verdicts (fork issue #539). The
// submit-time nudge is one shot: a worker that is busy, awaiting the user, or
// whose paste fails never learns the verdict — an approved pass included — and
// sits waiting until someone polls `ao review ls` by hand. A verdict a worker
// has not received is still owed, so a self-arming retry pass delivers it once
// the worker can take a nudge. Deliverable fuses are unchanged: the run's
// auto-inject policy, DeliveredAt at-most-once, and current-head == TargetSHA;
// a head that moved voids the verdict and ends the retries.

// deliveryRetryDelay is the interval between retry passes. Overridable for
// tests via WithDeliveryRetryDelay.
const deliveryRetryDelay = 30 * time.Second

// RedeliverUndeliveredReviewRuns is the daemon-startup pass: it delivers every
// terminal verdict the previous daemon may have left undelivered and arms the
// retry chain for whatever is still owed when it returns. Like the other
// startup passes, it is part of the manager contract so startup wiring cannot
// silently omit it.
func (s *Service) RedeliverUndeliveredReviewRuns(ctx context.Context) error {
	if s.lifecycle == nil || s.store == nil {
		return nil
	}
	owed, err := s.store.ListReviewRunsForDelivery(ctx)
	if err != nil {
		return err
	}
	if len(owed) == 0 {
		return nil
	}
	byWorker := make(map[domain.SessionID][]domain.ReviewRun, len(owed))
	for _, run := range owed {
		byWorker[run.SessionID] = append(byWorker[run.SessionID], run)
	}
	for workerID, runs := range byWorker {
		s.deliverOwed(ctx, workerID, runs)
	}
	// Each worker still owing a deliverable verdict armed the next pass from
	// deliverOwed; a fully settled or voided list ends the chain there.
	return nil
}

// deliverOwed runs one delivery attempt for workerID's still-owed verdicts and
// reports nothing: the retry chain, not the caller, decides what comes next.
// A worker that is gone stops the attempt silently — its verdicts stay listed
// by `ao review ls` but are no longer deliverable.
func (s *Service) deliverOwed(ctx context.Context, workerID domain.SessionID, runs []domain.ReviewRun) {
	rec, found, err := s.store.GetSession(ctx, workerID)
	if err != nil {
		slog.Default().WarnContext(ctx, "review delivery retry: session lookup failed", "session", workerID, "err", err)
		s.armDeliveryRetry()
		return
	}
	if !found || rec.IsTerminated || rec.Activity.State == domain.ActivityExited {
		return
	}
	// A verdict whose PR head moved on is void (the submit-time fuse skips it
	// the same way): leave it undelivered and stop retrying it.
	heads, err := s.currentHeadsByPR(ctx, workerID)
	if err != nil {
		slog.Default().WarnContext(ctx, "review delivery retry: head lookup failed", "session", workerID, "err", err)
		s.armDeliveryRetry()
		return
	}
	live := make([]domain.ReviewRun, 0, len(runs))
	for _, run := range runs {
		if run.Status == domain.ReviewRunComplete && run.DeliveredAt == nil && heads[run.PRURL] == run.TargetSHA {
			live = append(live, run)
		}
	}
	if len(live) == 0 {
		return
	}
	delivered, err := s.deliverSubmitted(ctx, workerID, live)
	if err != nil {
		slog.Default().WarnContext(ctx, "review delivery retry pass failed", "session", workerID, "runs", len(live), "err", err)
		s.armDeliveryRetry()
		return
	}
	if len(delivered) < len(live) {
		// The worker still cannot take the nudge; the armed pass tries again.
		s.armDeliveryRetry()
	}
}

// armDeliveryRetry schedules one retry pass after deliveryRetryDelay. Arming
// again before it fires replaces the pending pass, so a burst of suppressed
// submissions cannot stack passes.
func (s *Service) armDeliveryRetry() {
	if s.lifecycle == nil {
		return
	}
	s.deliveryRetryMu.Lock()
	defer s.deliveryRetryMu.Unlock()
	if s.deliveryRetryTimer != nil {
		s.deliveryRetryTimer.Stop()
	}
	s.deliveryRetryTimer = time.AfterFunc(s.deliveryRetryDelay, func() {
		ctx := context.Background()
		runs, err := s.store.ListReviewRunsForDelivery(ctx)
		if err != nil {
			slog.Default().WarnContext(ctx, "review delivery retry: work list read failed", "err", err)
			s.armDeliveryRetry()
			return
		}
		if len(runs) == 0 {
			return
		}
		if err := s.RedeliverUndeliveredReviewRuns(ctx); err != nil {
			slog.Default().WarnContext(ctx, "review delivery retry pass failed", "err", err)
			s.armDeliveryRetry()
		}
	})
}
