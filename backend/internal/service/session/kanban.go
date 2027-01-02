package session

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

// watchedPRURLsForSessions reads every active watch once and groups the
// exact-head pairs by watching session, so a list read costs one statement
// however many sessions it covers. A store failure leaves nothing watched: the
// statuses then read exactly as they did before this feature existed.
func (s *Service) watchedPRURLsForSessions(ctx context.Context, ids []domain.SessionID) map[domain.SessionID]map[string]bool {
	subs, err := s.store.ListActivePRSubscriptions(ctx)
	if err != nil {
		return nil
	}
	wanted := make(map[domain.SessionID]bool, len(ids))
	for _, id := range ids {
		wanted[id] = true
	}
	out := make(map[domain.SessionID]map[string]bool, len(subs))
	for _, sub := range subs {
		if !wanted[sub.SessionID] || sub.WantsEvent(domain.PREventReviewDecided) {
			continue
		}
		head := strings.ToLower(strings.TrimSpace(sub.HeadSHA))
		if head == "" {
			continue
		}
		if out[sub.SessionID] == nil {
			out[sub.SessionID] = map[string]bool{}
		}
		out[sub.SessionID][watchKey(sub.PRURL, head)] = true
	}
	return out
}

func watchKey(prURL, head string) string {
	return prURL + "\x00" + head
}

// markWatchedPRs decorates the PR facts with the session's active exact-head
// watches, so the status derivations can tell a worker waiting on CI from one
// that is idle. The fact is exact-head: a watch labels only the PR whose
// current head is the commit the watch was created for. A stale watch (the PR
// moved on) reads nothing here — the lifecycle path delivers the supersede
// notice and closes it — and an unknown PR head can never match.
func markWatchedPRs(prs []domain.PRFacts, watched map[string]bool) {
	for i := range prs {
		head := strings.ToLower(strings.TrimSpace(prs[i].HeadSHA))
		prs[i].WatchingCI = head != "" && watched[watchKey(prs[i].URL, head)]
	}
}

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
		SessionFacts:        toContractSessionFacts(rec, signalCapable),
		Interrupted:         interrupted,
		OnlySubagentsActive: onlySubagentsActive(rec),
		HasArtifactOutput:   rec.OutputType.HasArtifact(),
		AutoReview:          rec.AutoReviewEnabled,
		AutoInjectReview:    rec.AutoInjectReview,
		AutoInjectCI:        rec.AutoInjectCI,
		// Only a person's prompt resumes a done session. LatestInteractionAt
		// also counts messages from other sessions, such as an orchestrator's
		// note after the merge, which must leave the session done.
		HumanPromptAt: rec.Metadata.LatestUserPromptAt,
	}
}

// parentActivityFacts is the launch-scoped slice of the native hook-fact blob
// (ClaudeActivityFacts / CodexActivityFacts) that records the parent turn's
// own state. Children carries the lifecycle child entry's types, so a blob
// whose children are schema-damaged fails this decode the same way the
// lifecycle decode fails it: one damaged blob, one fallback to the displayed
// activity. The displayed Activity merges the parent with its running
// subagents, so without the parent state an idle parent with live children is
// indistinguishable from a working one.
type parentActivityFacts struct {
	LaunchID    string                     `json:"launchId"`
	ParentState domain.ActivityState       `json:"parentState"`
	Children    map[string]parentChildFact `json:"children,omitempty"`
}

type parentChildFact struct {
	Running bool  `json:"running"`
	At      int64 `json:"at"`
}

// onlySubagentsActive reports that the session reads active only because its
// subagents run while its own worker sits idle. The facts are launch-scoped:
// a blob from an earlier launch, a damaged blob, or a harness that keeps none
// leaves the displayed activity authoritative, so the AO-loop phrases keep
// today's meaning.
func onlySubagentsActive(rec domain.SessionRecord) bool {
	if rec.Activity.State != domain.ActivityActive {
		return false
	}
	var blob string
	switch rec.Harness {
	case domain.HarnessClaudeCode:
		blob = rec.Metadata.ClaudeActivityFacts
	case domain.HarnessCodex:
		blob = rec.Metadata.CodexActivityFacts
	default:
		return false
	}
	if blob == "" || rec.Metadata.RuntimeLaunchID == "" {
		return false
	}
	var facts parentActivityFacts
	if err := json.Unmarshal([]byte(blob), &facts); err != nil {
		return false
	}
	return facts.LaunchID == rec.Metadata.RuntimeLaunchID && facts.ParentState == domain.ActivityIdle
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
			WatchingCI:   pr.WatchingCI,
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
