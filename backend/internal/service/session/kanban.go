package session

import (
	"slices"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

func deriveKanbanPresentation(
	rec domain.SessionRecord,
	prs []domain.PRFacts,
	runs []domain.CurrentHeadReviewRun,
	interrupted bool,
	now time.Time,
	signalCapable bool,
) (contract.KanbanPresentation, []domain.PRFacts) {
	session := toContractKanbanSessionFacts(rec, interrupted, signalCapable)
	facts := toContractKanbanPRFacts(prs, runs)
	// Keep the store snapshot intact. Each link needs its own stage even
	// when another PR wins the session's board placement.
	rows := slices.Clone(prs)
	for i, pr := range facts {
		rows[i].KanbanColumn = contract.DerivePRKanbanColumn(session, pr)
	}
	return contract.DeriveKanbanPresentation(session, facts, now, noSignalGrace), rows
}

// toContractKanbanSessionFacts reads rec.OutputType, the persisted column
// lifecycle.Manager.ReconcileSessionOutputType maintains, as the source of
// truth for artifact-output placement rather than re-scanning the artifact
// directory on every Kanban derivation.
func toContractKanbanSessionFacts(rec domain.SessionRecord, interrupted, signalCapable bool) contract.KanbanSessionFacts {
	return contract.KanbanSessionFacts{
		SessionFacts:      toContractSessionFacts(rec, signalCapable),
		Interrupted:       interrupted,
		HasArtifactOutput: rec.OutputType.HasArtifact(),
		AutoReview:        rec.AutoReviewEnabled,
		AutoInjectReview:  rec.AutoInjectReview,
		AutoInjectCI:      rec.AutoInjectCI,
		// Only a person's prompt resumes a done session. LatestInteractionAt
		// also counts messages from other sessions, such as an orchestrator's
		// note after the merge, which must leave the session done.
		HumanPromptAt: rec.Metadata.LatestUserPromptAt,
	}
}

// prSettledAt is when a merged or closed PR reached that state; zero while it
// is open.
func prSettledAt(pr domain.PRFacts) time.Time {
	if !pr.Merged && !pr.Closed {
		return time.Time{}
	}
	return pr.StateChangedAt
}

func toContractKanbanPRFacts(prs []domain.PRFacts, runs []domain.CurrentHeadReviewRun) []contract.KanbanPRFacts {
	byPR := make(map[string]contract.KanbanReviewRunFacts, len(runs))
	for _, run := range runs {
		facts := byPR[run.PRURL]
		facts.Present = true
		facts.Running = facts.Running || run.Status == domain.ReviewRunRunning
		facts.ChangesRequested = facts.ChangesRequested || run.Verdict == domain.VerdictChangesRequested
		facts.Outcome = facts.Outcome || run.Verdict.Valid()
		facts.Failed = facts.Failed || run.Status == domain.ReviewRunFailed
		facts.Cancelled = facts.Cancelled || run.Status == domain.ReviewRunCancelled
		byPR[run.PRURL] = facts
	}

	out := make([]contract.KanbanPRFacts, len(prs))
	for i, pr := range prs {
		out[i] = contract.KanbanPRFacts{
			URL:          pr.URL,
			Draft:        pr.Draft,
			Merged:       pr.Merged,
			Closed:       pr.Closed,
			CI:           pr.CI,
			Review:       pr.Review,
			Mergeability: pr.Mergeability,
			UpdatedAt:    pr.UpdatedAt,
			SettledAt:    prSettledAt(pr),
			ReviewRun:    byPR[pr.URL],
			ExternalReview: contract.KanbanExternalReviewFacts{
				Approved:                  pr.ExternalApproved,
				ChangesRequested:          pr.ExternalChangesRequested,
				Comments:                  pr.ExternalComments,
				ChangesRequestedAddressed: pr.ChangesRequestedAddressed,
			},
		}
	}
	return out
}
