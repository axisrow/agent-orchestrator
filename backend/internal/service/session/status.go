package session

import (
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

// noSignalGrace is how long after spawn/restore a session may stay silent
// before its idle reading is downgraded to StatusNoSignal. It covers the
// agent's TUI boot plus the gap to the first activity-bearing hook callback
// (for Codex that is UserPromptSubmit, seconds after the auto-submitted spawn
// prompt — its SessionStart hook fires earlier but carries no activity state);
// past it, a silent session is indistinguishable from one with a broken hook
// pipeline, and the dashboard must not claim a confident "idle".
const noSignalGrace = 90 * time.Second

func deriveStatus(rec domain.SessionRecord, prs []domain.PRFacts, runs []domain.CurrentHeadReviewRun, now time.Time, signalCapable bool) domain.SessionStatus {
	status := contract.DeriveStatus(
		toContractSessionFacts(rec, signalCapable),
		toContractPRFacts(prs, runs),
		now,
		noSignalGrace,
	)
	return domain.SessionStatus(status)
}

// Derive this on each read so a clock transition never rewrites the
// sanitized failure or competes with PR status and activity updates.
func deriveQuotaResetState(rec domain.SessionRecord, now time.Time) string {
	failure := rec.Metadata.TurnFailure
	if rec.IsTerminated || rec.Activity.State != domain.ActivityWaitingInput ||
		failure == nil || failure.Reason != domain.TurnRefusalUsageLimit {
		return ""
	}
	if failure.ResetAt == nil || !domain.TurnResetValid(*failure.ResetAt, failure.At) {
		return "unknown"
	}
	if now.Before(*failure.ResetAt) {
		return "scheduled"
	}
	return "elapsed_unconfirmed"
}

func deriveSCMStatus(prs []domain.PRFacts, runs []domain.CurrentHeadReviewRun) domain.SessionStatus {
	return domain.SessionStatus(contract.DeriveSCMStatus(toContractPRFacts(prs, runs)))
}

func toContractSessionFacts(rec domain.SessionRecord, signalCapable bool) contract.SessionFacts {
	return contract.SessionFacts{
		Activity:       contract.ActivityState(rec.Activity.State),
		LastActivityAt: rec.Activity.LastActivityAt,
		HasSignal:      hasGenerationSignal(rec),
		SignalExpected: signalCapable && rec.Mode != domain.SessionModeChat,
		IsTerminated:   rec.IsTerminated,
		TurnFailureAt:  turnFailureVisibleAt(rec),
	}
}

// turnFailureVisibleAt exposes the recorded unclassified-failure time to the
// status derivation. A failure recorded by a NEWER signal than the one the
// activity timestamp reflects cannot happen — the failing signal stamps both —
// so presence plus the contract's freshness window is the whole rule. A
// recognized refusal explained itself (fork issue #496): it is no unclassified
// failure, whatever state later follows it.
func turnFailureVisibleAt(rec domain.SessionRecord) time.Time {
	failure := rec.Metadata.TurnFailure
	if failure == nil {
		return time.Time{}
	}
	switch failure.Reason {
	case domain.TurnRefusalRateLimit, domain.TurnRefusalUsageLimit, domain.TurnRefusalModelUnavailable:
		return time.Time{}
	}
	return failure.At
}

// hasGenerationSignal reports whether the CURRENT runtime generation has
// proven its hook pipeline to the daemon. A state-bearing hook stamps
// FirstSignalAt; a metadata-only receipt — e.g. a restored session's
// SessionStart naming its native identity — stamps NativeIdentityObservedAt
// without carrying turn activity. Either fact newer than the spawn/restore
// stamp (Activity.LastActivityAt) proves the runtime is alive and reaching the
// daemon, so a restored session that finished its work and will not prompt
// stays honest idle instead of degrading into no_signal. A receipt from an
// earlier generation predates the stamp and keeps the watchdog armed for a
// runtime that has really gone silent.
func hasGenerationSignal(rec domain.SessionRecord) bool {
	return !rec.FirstSignalAt.IsZero() ||
		rec.Metadata.NativeIdentityObservedAt.After(rec.Activity.LastActivityAt)
}

// toContractPRFacts maps stored PR facts onto the status contract, folding in
// the review runs recorded against each PR's current head. The status and the
// kanban presentation must see the same review-run facts, so the Ready-to-merge
// zone never fires while an AO review pass is still running (#335).
func toContractPRFacts(prs []domain.PRFacts, runs []domain.CurrentHeadReviewRun) []contract.PRFacts {
	running := make(map[string]bool, len(runs))
	for _, run := range runs {
		if run.Status == domain.ReviewRunRunning {
			running[run.PRURL] = true
		}
	}
	facts := make([]contract.PRFacts, len(prs))
	for i, pr := range prs {
		facts[i] = contract.PRFacts{
			URL:                       pr.URL,
			Draft:                     pr.Draft,
			Merged:                    pr.Merged,
			Closed:                    pr.Closed,
			CI:                        pr.CI,
			Review:                    pr.Review,
			Mergeability:              pr.Mergeability,
			ReviewComments:            pr.ReviewComments,
			SourceBranch:              pr.SourceBranch,
			TargetBranch:              pr.TargetBranch,
			ChangesRequestedAddressed: pr.ChangesRequestedAddressed,
			ReviewRunRunning:          running[pr.URL],
			WatchingCI:                pr.WatchingCI,
		}
	}
	return facts
}
