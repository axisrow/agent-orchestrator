package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// QuotaHeadSource reads a session's own workspace: the commit it is at and its
// recent history.
type QuotaHeadSource func(context.Context, domain.SessionRecord) (ports.WorkspaceObservation, error)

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

// WithQuotaHeadSource supplies the read that ties a resumed turn and an
// external-merge receipt to the exact head the session produced. Without it a
// session that has a pull request is neither resumed nor declared complete.
func WithQuotaHeadSource(head QuotaHeadSource) Option {
	return func(m *Manager) {
		if head != nil {
			m.quotaHead = head
		}
	}
}

// SetQuotaHeadSource late-binds the workspace read; see WithQuotaHeadSource.
func (m *Manager) SetQuotaHeadSource(head QuotaHeadSource) {
	if head != nil {
		m.quotaHead = head
	}
}

// SetSemanticResumer late-binds the accepted delivery of a resume: the session
// manager depends on this reducer, so it cannot be a constructor option.
// Unwired, no turn is resumed.
func (m *Manager) SetSemanticResumer(messenger ports.SemanticMessenger) {
	m.quotaResumer = messenger
}

// SetStaleReviewRetirer late-binds the end of a worker's pending review once
// its pull request is found merged elsewhere.
func (m *Manager) SetStaleReviewRetirer(retire func(context.Context, domain.SessionID) error) {
	m.staleReviewRetirer = retire
}

// At most one extra attempt is allowed after a positively proven pre-send
// failure. An uncertain dispatch is never replayed.
const quotaResumeMaxAttempts = 2

const quotaSCMFresh = 10 * time.Minute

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
//   - the session's PR merged elsewhere after the interruption, at the exact
//     head its workspace is at, with nothing else left open: a terminal
//     receipt, the pending review retired, no model request;
//   - that PR closed without a merge, merged at another head, or another of
//     its PRs still open: the work is not complete and is left to the user;
//   - quota verified back (never a passed reset time alone), its PR still at
//     the session's own head, SCM state fresh: the same session continues the
//     turn once, through a delivery the session itself has to accept.
//
// Everything else — an unreadable or stale SCM state, an unverified quota, an
// unreadable workspace, a turn the user already moved past or stopped — keeps
// waiting and records nothing. A turn that already has a decision only has
// that decision finished (settleQuotaInterruption). The worktree, logs and
// session are never removed.
func (m *Manager) ReconcileQuotaInterruption(ctx context.Context, id domain.SessionID) error {
	rec, found, err := m.store.GetSession(ctx, id)
	if err != nil || !found {
		return err
	}
	failure := rec.Metadata.TurnFailure
	if !quotaInterrupted(rec, failure) {
		return nil
	}
	decision := failure.Reconcile
	if decision != nil && decision.Outcome == domain.TurnReconcileMergedExternally {
		if decision.ReviewRetiredAt == nil {
			return m.retireQuotaReview(ctx, id, failure)
		}
		return nil
	}
	if decision != nil && decision.Outcome == domain.TurnReconcilePRClosedUnmerged {
		return nil
	}
	// Older builds recorded "resumed" before ACK; normalize that and a
	// crash-left intent to a truthful uncertain receipt. Never resend merely
	// because the daemon restarted or the same id wasn't observed.
	if decision != nil && decision.DeliveryID != "" && decision.AcceptedAt == nil && !decision.Retryable && (decision.Outcome == domain.TurnReconcilePending || decision.Outcome == domain.TurnReconcileResumed) && m.quotaTried[id] != decision.DeliveryID {
		if err := m.blockQuotaResume(ctx, id, failure, "resume dispatch is uncertain; no automatic replay"); err != nil {
			return err
		}
		rec, found, err = m.store.GetSession(ctx, id)
		if err != nil || !found || !quotaInterrupted(rec, rec.Metadata.TurnFailure) {
			return err
		}
		failure, decision = rec.Metadata.TurnFailure, rec.Metadata.TurnFailure.Reconcile
	}
	prs, err := m.store.ListPRsBySession(ctx, id)
	if err != nil {
		slog.Default().Debug("lifecycle: quota reconcile skipped, SCM state unknown", "session", id, "err", err)
		return nil
	}
	now := m.clock()
	var merged *domain.PullRequest
	var open []domain.PullRequest
	for i := range prs {
		pr := &prs[i]
		if pr.Merged && !pr.MergedAtProvider.IsZero() && !pr.MergedAtProvider.After(failure.At) {
			continue // a prior task's merge cannot complete this episode
		}
		if !pr.LastSeenAt.After(failure.At) || pr.LastSeenAt.After(now.Add(domain.TurnFailureFreshWindow)) || now.Sub(pr.LastSeenAt) > quotaSCMFresh {
			return nil
		}
		switch {
		case pr.Merged:
			if pr.MergedAtProvider.IsZero() || pr.MergeCommitSHA == "" || pr.MergedAtProvider.After(now) || pr.MergedAtProvider.After(pr.LastSeenAt) {
				return nil // no verified, chronologically consistent merge time or commit
			}
			if merged != nil {
				return nil // multiple new merges cannot identify the interrupted work
			}
			merged = pr
		case pr.Closed:
			_, err := m.recordTurnReconcile(ctx, rec, preserveQuotaDelivery(decision, &domain.TurnReconcile{
				Outcome: domain.TurnReconcilePRClosedUnmerged, Reason: "pull request closed without a merge", PRURL: pr.URL, HeadSHA: pr.HeadSHA,
			}))
			return err
		default:
			open = append(open, *pr)
		}
	}
	if merged != nil {
		return m.retireMergedInterruption(ctx, rec, merged, len(open) > 0)
	}
	if len(open) > 0 {
		actionable, err := m.exactOpenWork(ctx, rec, open)
		if err != nil || !actionable {
			return err
		}
	}
	// A prior decision is bounded to this episode. The only possible replay
	// is an explicitly proven pre-send failure, after ALL the same guards.
	if decision != nil {
		if !decision.Retryable || decision.AcceptedAt != nil || decision.DeliveryID == "" || m.quotaTried[id] == decision.DeliveryID {
			return nil
		}
		if decision.Attempts >= quotaResumeMaxAttempts {
			return m.blockQuotaResume(ctx, id, failure, "resume pre-send retry bound exhausted")
		}
	}
	if failure.ResetAt != nil && now.Before(*failure.ResetAt) {
		return nil
	}
	// Codex TUI has no verified correlated semantic-acceptance signal yet.
	// Do not confuse a pane write or native prompt held on screen with ACK.
	if rec.Harness == domain.HarnessCodex && domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeTUI {
		_, err := m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{Outcome: domain.TurnReconcileBlocked, Reason: "native Codex continuation acceptance is not verified"})
		return err
	}
	if m.quotaResumer == nil || m.quota == nil || m.quota.VerifyQuota(ctx, rec) != ports.QuotaStateAvailable {
		return nil
	}
	if decision == nil {
		decision = &domain.TurnReconcile{DeliveryID: "quota-resume:" + string(id) + ":" + strconv.FormatInt(failure.At.UnixNano(), 10)}
	}
	next := *decision
	next.Outcome, next.Retryable, next.Reason = domain.TurnReconcilePending, false, ""
	return m.deliverQuotaResume(ctx, rec, failure, &next)
}

// A later SCM fact may supersede uncertain dispatch, but never erase its
// durable id/attempt evidence (not even after an external merge).
func preserveQuotaDelivery(previous, next *domain.TurnReconcile) *domain.TurnReconcile {
	if previous != nil {
		next.DeliveryID, next.Attempts, next.AcceptedAt = previous.DeliveryID, previous.Attempts, previous.AcceptedAt
	}
	return next
}

// exactOpenWork reports whether every open pull request is still the session's
// own work: at the commit its workspace is at, or behind it by a commit the
// session made and has not pushed. A head someone else moved is blocked; a
// head or workspace that cannot be read only waits.
func (m *Manager) exactOpenWork(ctx context.Context, rec domain.SessionRecord, open []domain.PullRequest) (bool, error) {
	if m.quotaHead == nil {
		return false, nil
	}
	obs, err := m.quotaHead(ctx, rec)
	if err != nil || obs.HeadSHA == "" {
		return false, nil //nolint:nilerr // an unreadable workspace is unknown, not a decision: the tick waits and reads again
	}
	for _, pr := range open {
		if pr.HeadSHA == "" {
			return false, nil
		}
		own := pr.HeadSHA == obs.HeadSHA || slices.ContainsFunc(obs.Commits, func(c ports.WorkspaceCommit) bool { return c.SHA == pr.HeadSHA })
		if own {
			continue
		}
		_, err := m.recordTurnReconcile(ctx, rec, preserveQuotaDelivery(rec.Metadata.TurnFailure.Reconcile, &domain.TurnReconcile{
			Outcome: domain.TurnReconcileBlocked, Reason: "pull request head is not the session's work", PRURL: pr.URL, HeadSHA: pr.HeadSHA,
		}))
		return false, err
	}
	return true, nil
}

// retireMergedInterruption records the terminal outcome of a pull request that
// merged elsewhere while its session sat interrupted, then retires the
// session's pending review of it. The merge is the session's result only at
// the exact head its workspace is at: commits left beyond it mean work is
// left behind, which is blocked, not complete.
func (m *Manager) retireMergedInterruption(ctx context.Context, rec domain.SessionRecord, merged *domain.PullRequest, openLeft bool) error {
	decision := &domain.TurnReconcile{
		Outcome: domain.TurnReconcileMergedExternally, PRURL: merged.URL, HeadSHA: merged.HeadSHA, MergeCommitSHA: merged.MergeCommitSHA,
	}
	switch {
	case merged.HeadSHA == "" || m.quotaHead == nil:
		return nil
	case openLeft:
		decision = &domain.TurnReconcile{Outcome: domain.TurnReconcileBlocked, Reason: "another pull request is still open", PRURL: merged.URL, HeadSHA: merged.HeadSHA}
	default:
		obs, err := m.quotaHead(ctx, rec)
		if err != nil || obs.HeadSHA == "" {
			return nil //nolint:nilerr // an unreadable workspace is unknown, not a decision: the tick waits and reads again
		}
		if obs.HeadSHA != merged.HeadSHA {
			decision = &domain.TurnReconcile{
				Outcome: domain.TurnReconcileBlocked, Reason: "merged pull request is not at the session's head; work is left behind",
				PRURL: merged.URL, HeadSHA: merged.HeadSHA,
			}
		}
	}
	decision = preserveQuotaDelivery(rec.Metadata.TurnFailure.Reconcile, decision)
	recorded, err := m.recordTurnReconcile(ctx, rec, decision)
	if err != nil || !recorded || decision.Outcome != domain.TurnReconcileMergedExternally {
		return err
	}
	return m.retireQuotaReview(ctx, rec.ID, rec.Metadata.TurnFailure)
}

// deliverQuotaResume persists the intent before any possibly irreversible
// dispatch. Only a correlated native ACK or a trusted accepted Chat delivery
// may turn it into Resumed; errors after dispatch are uncertain.
func (m *Manager) deliverQuotaResume(ctx context.Context, rec domain.SessionRecord, failure *domain.TurnFailure, decision *domain.TurnReconcile) error {
	if m.quotaTried == nil {
		m.quotaTried = map[domain.SessionID]string{}
	}
	m.quotaTried[rec.ID] = decision.DeliveryID
	decision.Attempts++
	recorded, err := m.recordTurnReconcile(ctx, rec, decision)
	if err != nil || !recorded {
		return err
	}
	err = m.quotaResumer.SendSemantic(ctx, rec.ID, quotaResumeMessage, decision.DeliveryID)
	switch {
	case errors.Is(err, ports.ErrPromptHeldQueued):
		return m.blockQuotaResume(ctx, rec.ID, failure, "resume text may be held in the message queue; no automatic replay")
	case errors.Is(err, ports.ErrSemanticNotSent):
		return m.amendQuotaReconcile(ctx, rec.ID, failure, func(d *domain.TurnReconcile) {
			if d.AcceptedAt == nil {
				d.Retryable = d.Attempts < quotaResumeMaxAttempts
				if d.Retryable {
					d.Reason = "dispatch proved not sent; bounded recovery requires fresh guards"
				} else {
					d.Outcome, d.Reason = domain.TurnReconcileBlocked, "resume pre-send retry bound exhausted"
				}
			}
		})
	case err != nil:
		return m.blockQuotaResume(ctx, rec.ID, failure, "resume dispatch is uncertain; no automatic replay")
	}
	// Transport success alone is not native acceptance. Only a correlated
	// activity ACK may mark the episode resumed; no ACK means uncertain.
	return m.blockQuotaResume(ctx, rec.ID, failure, "resume dispatch has no correlated acceptance; no automatic replay")
}

func (m *Manager) blockQuotaResume(ctx context.Context, id domain.SessionID, turn *domain.TurnFailure, reason string) error {
	return m.amendQuotaReconcile(ctx, id, turn, func(d *domain.TurnReconcile) {
		if d.AcceptedAt == nil {
			d.Outcome, d.Reason, d.Retryable = domain.TurnReconcileBlocked, reason, false
		}
	})
}

// retireQuotaReview ends the worker's pending review of its merged pull
// request. A failure is logged and retried on a later tick: ending a review
// twice is a no-op, so the receipt records only a retirement that happened.
func (m *Manager) retireQuotaReview(ctx context.Context, id domain.SessionID, turn *domain.TurnFailure) error {
	if m.staleReviewRetirer == nil {
		return nil
	}
	if err := m.staleReviewRetirer(ctx, id); err != nil {
		slog.Default().Warn("lifecycle: pending review of an externally merged pull request not retired", "session", id, "err", err)
		return nil
	}
	at := m.clock()
	return m.amendQuotaReconcile(ctx, id, turn, func(d *domain.TurnReconcile) { d.ReviewRetiredAt = &at })
}

// amendQuotaReconcile re-reads the session and rewrites the decision recorded
// for the same interrupted turn. A turn that moved on takes no rewrite.
func (m *Manager) amendQuotaReconcile(ctx context.Context, id domain.SessionID, turn *domain.TurnFailure, amend func(*domain.TurnReconcile)) error {
	rec, found, err := m.store.GetSession(ctx, id)
	if err != nil || !found {
		return err
	}
	failure := rec.Metadata.TurnFailure
	if !failure.SameTurn(turn) || failure.Reconcile == nil {
		return nil
	}
	amend(failure.Reconcile)
	_, err = m.recordTurnReconcile(ctx, rec, failure.Reconcile)
	return err
}

// quotaInterrupted reports whether the session still sits at the pause a
// provider refusal left: waiting for a resend, with no later signal. A turn
// the user interrupted, resumed by hand, or a session they stopped is not it.
func quotaInterrupted(rec domain.SessionRecord, failure *domain.TurnFailure) bool {
	if failure == nil || rec.IsTerminated || rec.Activity.State != domain.ActivityWaitingInput {
		return false
	}
	// A screen explains why a worker is parked, but only authoritative
	// provider evidence may enable reconciliation or its side effects.
	if failure.Source == domain.TurnFailureSourceScreen {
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
	if decision.Outcome == domain.TurnReconcileMergedExternally && decision.ReviewRetiredAt != nil && rec.Activity.State == domain.ActivityWaitingInput {
		rec.Activity.State = domain.ActivityIdle
		rec.Activity.LastActivityAt = decision.At
		rec.UpdatedAt = decision.At
	}
	keepTurnFailureFacts(rec.Harness, &rec.Metadata)
	applied, err := m.store.UpdateSessionFromActivitySignal(ctx, rec, rec.Revision)
	if err == nil && !applied {
		slog.Default().Debug("lifecycle: quota reconcile lost a session write race", "session", rec.ID)
	}
	return applied, err
}
