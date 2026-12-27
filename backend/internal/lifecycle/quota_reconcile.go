package lifecycle

import (
	"context"
	"log/slog"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionguard"
)

// WithQuotaVerifier supplies the proof a quota-interrupted turn waits for
// before it is resumed (fork issue #678). Without it no turn is resumed; the
// outcomes SCM facts decide still are.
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
// nothing. A quota verifier is needed for the resume alone. The worktree,
// logs and session are never removed.
func (m *Manager) ReconcileQuotaInterruption(ctx context.Context, id domain.SessionID) error {
	if m.guard == nil {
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
			_, err := m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{
				Outcome: domain.TurnReconcilePRClosedUnmerged, Reason: "pull request closed without a merge", PRURL: pr.URL,
			})
			return err
		default:
			open = true
		}
	}
	if merged != nil {
		decision := &domain.TurnReconcile{Outcome: domain.TurnReconcileMergedExternally, PRURL: merged.URL, MergeCommitSHA: merged.MergeCommitSHA}
		if open {
			decision = &domain.TurnReconcile{Outcome: domain.TurnReconcileBlocked, Reason: "another pull request is still open", PRURL: merged.URL}
		}
		_, err := m.recordTurnReconcile(ctx, rec, decision)
		return err
	}
	if failure.ResetAt != nil && m.clock().Before(*failure.ResetAt) {
		return nil
	}
	if m.quota == nil || m.quota.VerifyQuota(ctx, rec) != ports.QuotaStateAvailable {
		return nil
	}
	// The decision is durable before anything is sent: a session that changed
	// under this tick takes none, and a restart mid-send may leave a turn
	// stopped for the user to resume, never resumed twice.
	recorded, err := m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{Outcome: domain.TurnReconcileResumed})
	if err != nil || !recorded {
		return err
	}
	outcome, err := m.guard.NudgeUrgent(ctx, id, quotaResumeMessage, m.urgentNudgeWaitingInputSafe)
	if err != nil {
		return err
	}
	if outcome == sessionguard.Sent {
		return nil
	}
	// The guard wrote nothing, so the record must not claim it did.
	current, found, err := m.store.GetSession(ctx, id)
	if err != nil || !found {
		return err
	}
	decided := current.Metadata.TurnFailure
	if !decided.SameTurn(failure) || decided.Reconcile == nil || decided.Reconcile.Outcome != domain.TurnReconcileResumed {
		return nil
	}
	_, err = m.recordTurnReconcile(ctx, current, &domain.TurnReconcile{
		Outcome: domain.TurnReconcileBlocked, Reason: "resume refused by the session guard",
	})
	return err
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

// recordTurnReconcile writes one decision onto the failure record of the
// session as loaded and into its durable hook-fact blob, under that record's
// revision: a session changed since the load takes no decision. It reports
// whether the write landed. Only a harness with that blob can keep a decision,
// so only there may one be made.
func (m *Manager) recordTurnReconcile(ctx context.Context, rec domain.SessionRecord, decision *domain.TurnReconcile) (bool, error) {
	failure := rec.Metadata.TurnFailure
	if failure == nil {
		return false, nil
	}
	switch rec.Harness {
	case domain.HarnessClaudeCode, domain.HarnessCodex:
	default:
		return false, nil
	}
	decision.At = m.clock()
	recorded := *failure
	recorded.Reconcile = decision
	rec.Metadata.TurnFailure = &recorded
	keepTurnFailureFacts(rec.Harness, &rec.Metadata)
	applied, err := m.store.UpdateSessionFromActivitySignal(ctx, rec, rec.Revision)
	if err == nil && !applied {
		slog.Default().Debug("lifecycle: quota reconcile lost a session write race", "session", rec.ID)
	}
	return applied, err
}
