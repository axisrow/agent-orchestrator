package lifecycle

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"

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

// quotaResumeMaxAttempts bounds deliveries of one resume: the first, and one
// recovery by a manager that starts after a crash left it unaccepted.
const quotaResumeMaxAttempts = 2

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
	if failure.Reconcile != nil {
		return m.settleQuotaInterruption(ctx, rec, failure)
	}
	prs, err := m.store.ListPRsBySession(ctx, id)
	if err != nil {
		slog.Default().Debug("lifecycle: quota reconcile skipped, SCM state unknown", "session", id, "err", err)
		return nil
	}
	var merged *domain.PullRequest
	var open []domain.PullRequest
	for i := range prs {
		pr := &prs[i]
		if pr.Merged && !pr.MergedAtProvider.IsZero() && !pr.MergedAtProvider.After(failure.At) {
			continue
		}
		if !pr.LastSeenAt.After(failure.At) {
			return nil
		}
		switch {
		case pr.Closed:
			_, err := m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{
				Outcome: domain.TurnReconcilePRClosedUnmerged, Reason: "pull request closed without a merge", PRURL: pr.URL, HeadSHA: pr.HeadSHA,
			})
			return err
		case pr.Merged:
			merged = pr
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
	if failure.ResetAt != nil && m.clock().Before(*failure.ResetAt) {
		return nil
	}
	if m.quotaResumer == nil || m.quota == nil || m.quota.VerifyQuota(ctx, rec) != ports.QuotaStateAvailable {
		return nil
	}
	return m.deliverQuotaResume(ctx, rec, failure, &domain.TurnReconcile{
		Outcome:    domain.TurnReconcileResumed,
		DeliveryID: "quota-resume:" + string(id) + ":" + strconv.FormatInt(failure.At.UnixNano(), 10),
	})
}

// settleQuotaInterruption finishes what an earlier tick decided for this turn.
// A resume a crash left unaccepted is delivered once more, by a manager that
// has not tried it, up to the attempt bound; the delivery itself refuses a
// second copy, so this is a recovery and not a replay. A merged turn whose
// review is still pending has it retired again.
func (m *Manager) settleQuotaInterruption(ctx context.Context, rec domain.SessionRecord, failure *domain.TurnFailure) error {
	decision := failure.Reconcile
	switch decision.Outcome {
	case domain.TurnReconcileResumed:
		if decision.AcceptedAt != nil || decision.DeliveryID == "" || m.quotaResumer == nil || m.quotaTried[rec.ID] {
			return nil
		}
		if decision.Attempts >= quotaResumeMaxAttempts {
			return m.blockQuotaResume(ctx, rec.ID, failure, "resume was never accepted by the session")
		}
		next := *decision
		return m.deliverQuotaResume(ctx, rec, failure, &next)
	case domain.TurnReconcileMergedExternally:
		if decision.ReviewRetiredAt == nil {
			return m.retireQuotaReview(ctx, rec.ID, failure)
		}
	}
	return nil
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
		_, err := m.recordTurnReconcile(ctx, rec, &domain.TurnReconcile{
			Outcome: domain.TurnReconcileBlocked, Reason: "pull request head is not the session's work", PRURL: pr.URL, HeadSHA: pr.HeadSHA,
		})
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
	recorded, err := m.recordTurnReconcile(ctx, rec, decision)
	if err != nil || !recorded || decision.Outcome != domain.TurnReconcileMergedExternally {
		return err
	}
	return m.retireQuotaReview(ctx, rec.ID, rec.Metadata.TurnFailure)
}

// deliverQuotaResume records a delivery attempt before making it, so what was
// sent is on disk whichever way the daemon ends. An attempt that fails leaves
// the record unaccepted: this manager sends no more, and a later one may
// recover it once. Text the surface would only queue is terminal.
func (m *Manager) deliverQuotaResume(ctx context.Context, rec domain.SessionRecord, failure *domain.TurnFailure, decision *domain.TurnReconcile) error {
	if m.quotaTried == nil {
		m.quotaTried = map[domain.SessionID]bool{}
	}
	m.quotaTried[rec.ID] = true
	decision.Attempts++
	recorded, err := m.recordTurnReconcile(ctx, rec, decision)
	if err != nil || !recorded {
		return err
	}
	err = m.quotaResumer.SendSemantic(ctx, rec.ID, quotaResumeMessage, decision.DeliveryID)
	switch {
	case errors.Is(err, ports.ErrPromptHeldQueued):
		return m.blockQuotaResume(ctx, rec.ID, failure, "resume text would queue behind input already held in the session")
	case err != nil:
		return err
	}
	return m.acceptQuotaResume(ctx, rec.ID, failure)
}

func (m *Manager) acceptQuotaResume(ctx context.Context, id domain.SessionID, turn *domain.TurnFailure) error {
	at := m.clock()
	return m.amendQuotaReconcile(ctx, id, turn, func(d *domain.TurnReconcile) { d.AcceptedAt = &at })
}

func (m *Manager) blockQuotaResume(ctx context.Context, id domain.SessionID, turn *domain.TurnFailure, reason string) error {
	return m.amendQuotaReconcile(ctx, id, turn, func(d *domain.TurnReconcile) {
		*d = domain.TurnReconcile{Outcome: domain.TurnReconcileBlocked, Reason: reason, DeliveryID: d.DeliveryID, Attempts: d.Attempts}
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
