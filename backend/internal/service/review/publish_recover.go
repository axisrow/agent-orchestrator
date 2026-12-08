package review

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// Bounded automatic recovery of uncertain review publications (fork issue
// #407). A publication POST that times out leaves the run uncertain: GitHub may
// or may not have accepted it. Reconciliation against the saved run marker
// resolves that ambiguity without a second POST whenever the review landed;
// only a definitive not-found may publish the saved result again, within a
// persisted attempt budget, serialized by the same publish mutex as every
// other attempt.

const (
	// maxPublicationAttempts is the number of provider POSTs one review run may
	// consume on the automatic path: the submit-time publication plus the
	// automatic retries. It is persisted (review_run.publish_attempts) so a
	// daemon restart cannot reset the budget and keep a transport that keeps
	// losing publications looping. An operator's explicit `ao review publish`
	// is not budgeted — it reconciles before posting, so it cannot duplicate a
	// review, and it is the manual recovery this budget must keep available.
	maxPublicationAttempts = 2
	// autoPublicationRetryDelay is the base backoff before an automatic
	// recovery pass; it doubles with each consumed attempt. The delay also
	// gives a provider that just accepted the lost POST time to list the new
	// review, so the reconciliation sees it instead of reading a stale
	// not-found as definitive. Overridable for tests.
	autoPublicationRetryDelay = 30 * time.Second
	// publicationRecoveryTimeout bounds one automatic pass.
	publicationRecoveryTimeout = 2 * time.Minute
	// maxRecoveryBackoffShift caps the backoff doubling.
	maxRecoveryBackoffShift = 4
)

// exhaustedPublicationError is the reason a run past its budget keeps: what
// happened and the manual recovery that stays available.
func exhaustedPublicationError(workerID domain.SessionID, run *domain.ReviewRun) string {
	return fmt.Sprintf("automatic publication retry budget exhausted after %d provider attempts; run `ao review publish --session %s --run %s` to recover manually", run.PublishAttempts, workerID, run.ID)
}

// RecoverUncertainPublications is the daemon-startup pass: it processes every
// completed run whose publication outcome is unknown. Runs past their POST
// budget stay in the list on purpose — each pass reconciles them (a found
// review is still proof, without another POST) and refreshes the exhaustion
// reason; the gate in publishOne denies the republication. Each pass
// reconciles against the provider first and only posts after a definitive
// not-found, so it can run for runs left uncertain by a previous daemon's
// death without risking a duplicate review.
func (s *Service) RecoverUncertainPublications(ctx context.Context) error {
	if s.publisher == nil || s.store == nil {
		return nil
	}
	runs, err := s.store.ListReviewRunsForPublicationRecovery(ctx)
	if err != nil {
		return err
	}
	for _, run := range runs {
		s.recoverPublication(ctx, run.SessionID, run.ID)
	}
	return nil
}

// schedulePublicationRecovery arms the follow-up pass after a publication
// attempt ended with an outcome-unknown POST. Runs at the budget's end record
// the exhaustion reason and the manual recovery option instead of scheduling.
// It is only called from the automatic paths; an operator's explicit retry
// reports its outcome and leaves the timing to the operator.
func (s *Service) schedulePublicationRecovery(ctx context.Context, workerID domain.SessionID, run *domain.ReviewRun) {
	if run.PublishState != domain.ReviewPublishUncertain {
		return
	}
	if run.PublishAttempts >= maxPublicationAttempts {
		s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", exhaustedPublicationError(workerID, run))
		return
	}
	shift := run.PublishAttempts
	if shift > maxRecoveryBackoffShift {
		shift = maxRecoveryBackoffShift
	}
	delay := s.publicationRetryDelay << shift
	runID := run.ID
	slog.Default().InfoContext(ctx, "review publication outcome unknown; automatic recovery scheduled", "session", workerID, "run", runID, "attempts", run.PublishAttempts, "delay", delay)
	time.AfterFunc(delay, func() {
		s.recoverPublication(context.Background(), workerID, runID)
	})
}

// recoverPublication runs one bounded automatic recovery pass for the run:
// reconciliation first, a budget-gated republication of the saved result only
// on a definitive not-found. Every step serializes on the publish mutex, so a
// pass cannot interleave with a submission, an explicit retry, or another
// pass. A pass whose lookup fails records the reason and stops — it never
// chains another pass, so a provider that stays unreachable cannot be polled
// forever; the next daemon start reconciles again.
func (s *Service) recoverPublication(ctx context.Context, workerID domain.SessionID, runID string) {
	ctx, cancel := context.WithTimeout(ctx, publicationRecoveryTimeout)
	defer cancel()
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	run, ok, err := s.store.GetReviewRun(ctx, runID)
	if err != nil || !ok {
		// The row is unreadable or gone: reconciliation must not publish on a
		// guess, and the run has no recoverable state to report against.
		return
	}
	if run.SessionID != workerID || run.Status != domain.ReviewRunComplete || run.Verdict == domain.VerdictNone {
		return
	}
	if run.PublishState != domain.ReviewPublishUncertain && run.PublishState != domain.ReviewPublishPublishing {
		return
	}
	// Facts AO held when the run finished may be hours stale; refresh the PR so
	// head validation compares against the provider's current head. Unlike the
	// trigger path, an automatic pass acts on the refresh outcome (fork issue
	// #407): a failed refresh leaves the stored facts unconfirmed, so the pass
	// reconciles the existing-publication proof but never posts — an operator's
	// explicit retry stays the recovery path on stale facts.
	refreshed := true
	var refreshErr error
	if s.prRefresher != nil {
		refreshCtx, refreshCancel := context.WithTimeout(ctx, prRefreshTimeout)
		refreshErr = s.prRefresher.RefreshPR(refreshCtx, workerID, run.PRURL)
		if refreshErr != nil {
			refreshed = false
			slog.Default().WarnContext(ctx, "review publication recovery: refresh PR failed; automatic posting blocked until the provider confirms current metadata", "session", workerID, "run", runID, "err", refreshErr)
		}
		refreshCancel()
	}
	if !refreshed {
		s.publishOne(ctx, workerID, &run, publishReconcile, fmt.Sprintf("automatic publication postponed: the pull request's current metadata could not be confirmed at the provider (%v); run `ao review publish --session %s --run %s` to recover manually", refreshErr, workerID, run.ID))
		return
	}
	if s.publishOne(ctx, workerID, &run, publishAuto, "") {
		s.schedulePublicationRecovery(ctx, workerID, &run)
	}
}
