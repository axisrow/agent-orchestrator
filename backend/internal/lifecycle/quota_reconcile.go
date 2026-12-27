package lifecycle

import (
	"context"
	"log/slog"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionguard"
)

// WithQuotaVerifier supplies the proof a quota-interrupted turn waits for
// before it is resumed (fork issue #678). Without it no turn is resumed.
func WithQuotaVerifier(verifier ports.QuotaVerifier) Option {
	return func(m *Manager) {
		if verifier != nil {
			m.quota = verifier
		}
	}
}

// quotaResumeMessage is what continues an interrupted turn. It names no task:
// the session's own context holds it. Side effects that may already have
// landed are checked, never replayed blind.
const quotaResumeMessage = "Your previous turn was interrupted by a provider rate limit and was not resumed. " +
	"Continue the interrupted task from where that turn stopped. " +
	"Before repeating any step with an external side effect (a push, a pull request, a comment), check whether it already happened."

// ReconcileQuotaInterruption is one clock tick over one session's
// quota-interrupted turn (fork issue #678). It decides only what durable facts
// prove, and records each decision exactly once on the failure's own record:
//
//   - the session's PR merged elsewhere after the interruption, with nothing
//     else left open: a terminal merged outcome, no model request;
//   - that PR closed without a merge, or another of its PRs still open: the
//     work is not complete and is left to the user;
//   - quota verified back (never a passed reset time alone) while the SCM
//     state is fresh: the same session continues the turn once.
//
// Everything else — an unreadable or stale SCM state, an unverified quota, a
// turn the user already moved past or stopped — keeps waiting and records
// nothing. The worktree, logs and session are never removed.
func (m *Manager) ReconcileQuotaInterruption(ctx context.Context, id domain.SessionID) error {
	if m.guard == nil || m.quota == nil {
		return nil
	}
	rec, found, err := m.store.GetSession(ctx, id)
	if err != nil || !found {
		return err
	}
	failure := rec.Metadata.TurnFailure
	if !quotaInterrupted(rec, failure) || failure.Reconcile != nil {
		return nil
	}
	prs, err := m.store.ListPRsBySession(ctx, id)
	if err != nil {
		slog.Default().Debug("lifecycle: quota reconcile skipped, SCM state unknown", "session", id, "err", err)
		return nil
	}
	var merged *domain.PullRequest
	open := false
	for i := range prs {
		pr := &prs[i]
		if pr.Merged && !pr.MergedAtProvider.IsZero() && !pr.MergedAtProvider.After(failure.At) {
			continue
		}
		if !pr.LastSeenAt.After(failure.At) {
			return nil
		}
		switch {
		case pr.Merged:
			merged = pr
		case pr.Closed:
			return m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{
				Outcome: domain.TurnReconcilePRClosedUnmerged, Reason: "pull request closed without a merge", PRURL: pr.URL,
			})
		default:
			open = true
		}
	}
	if merged != nil {
		if open {
			return m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{
				Outcome: domain.TurnReconcileBlocked, Reason: "another pull request is still open", PRURL: merged.URL,
			})
		}
		return m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{
			Outcome: domain.TurnReconcileMergedExternally, PRURL: merged.URL, MergeCommitSHA: merged.MergeCommitSHA,
		})
	}
	if failure.ResetAt != nil && m.clock().Before(*failure.ResetAt) {
		return nil
	}
	if m.quota.VerifyQuota(ctx, rec) != ports.QuotaStateAvailable {
		return nil
	}
	// The decision is durable before anything is sent: a restart mid-send may
	// leave a turn stopped for the user to resume, never resumed twice.
	if err := m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{Outcome: domain.TurnReconcileResumed}); err != nil {
		return err
	}
	outcome, err := m.guard.NudgeUrgent(ctx, id, quotaResumeMessage, m.urgentNudgeWaitingInputSafe)
	if err != nil {
		return err
	}
	if outcome != sessionguard.Sent {
		return m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{
			Outcome: domain.TurnReconcileBlocked, Reason: "resume refused by the session guard",
		})
	}
	return nil
}

// quotaInterrupted reports whether the session still sits at the pause a
// provider refusal left: waiting for a resend, with no later signal. A turn
// the user interrupted, resumed by hand, or a session they stopped is not it.
func quotaInterrupted(rec domain.SessionRecord, failure *domain.TurnFailure) bool {
	if failure == nil || rec.IsTerminated || rec.Activity.State != domain.ActivityWaitingInput {
		return false
	}
	if failure.Reason != domain.TurnRefusalRateLimit && failure.Reason != domain.TurnRefusalUsageLimit {
		return false
	}
	return !rec.Activity.LastActivityAt.After(failure.At)
}

// recordTurnReconcile writes one decision onto the failure's record and its
// durable hook-fact blob. Only a harness with that blob can keep a decision,
// so only there may one be made.
func (m *Manager) recordTurnReconcile(ctx context.Context, rec domain.SessionRecord, decision *domain.TurnReconcile) error {
	switch rec.Harness {
	case domain.HarnessClaudeCode, domain.HarnessCodex:
	default:
		return nil
	}
	decision.At = m.clock()
	rec.Metadata.TurnFailure.Reconcile = decision
	keepTurnFailureFacts(rec.Harness, &rec.Metadata)
	applied, err := m.store.UpdateSessionFromActivitySignal(ctx, rec, rec.Revision)
	if err == nil && !applied {
		slog.Default().Debug("lifecycle: quota reconcile lost a session write race", "session", rec.ID)
	}
	return err
}
