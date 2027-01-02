package review

import (
	"sort"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

// StateStatus is the per-PR review planning state.
type StateStatus = contract.AOReviewState

const (
	// ReviewStateNeedsReview means an eligible PR has no current AO approval or running pass.
	ReviewStateNeedsReview = contract.AOReviewNeedsReview
	// ReviewStateRunning means a review run is already active for the PR's current head.
	ReviewStateRunning = contract.AOReviewRunning
	// ReviewStateUpToDate means AO approved the PR's current head.
	ReviewStateUpToDate = contract.AOReviewUpToDate
	// ReviewStateChangesRequested means AO requested changes on the PR's current head.
	ReviewStateChangesRequested = contract.AOReviewChangesRequested
	// ReviewStateIneligible means the PR is closed, merged, missing required
	// facts, draft, or has a confirmed merge conflict.
	ReviewStateIneligible = contract.AOReviewIneligible
)

// PRReviewState is one PR-scoped review decision for a worker session.
type PRReviewState struct {
	PRURL       string            `json:"prUrl"`
	PRNumber    int               `json:"prNumber"`
	Title       string            `json:"title"`
	TargetSHA   string            `json:"targetSha"`
	Status      StateStatus       `json:"status" enum:"needs_review,running,up_to_date,changes_requested,ineligible"`
	Stalled     bool              `json:"stalled,omitempty"`
	LatestRun   *domain.ReviewRun `json:"latestRun,omitempty"`
	PreviousRun *domain.ReviewRun `json:"previousRun,omitempty"`
}

// reviewIneligibility is derived only from the same current PR facts used by
// the shared manual/automatic planner. It does not conflate CI or required
// reviews with confirmed merge conflicts.
type reviewIneligibility string

const (
	reviewEligible      reviewIneligibility = ""
	reviewMissingFacts  reviewIneligibility = "missing_facts"
	reviewClosed        reviewIneligibility = "closed"
	reviewDraft         reviewIneligibility = "draft"
	reviewMergeConflict reviewIneligibility = "merge_conflict"
)

func prReviewIneligibility(pr domain.PullRequest) reviewIneligibility {
	switch {
	case pr.URL == "" || pr.HeadSHA == "":
		return reviewMissingFacts
	case pr.Merged || pr.Closed:
		return reviewClosed
	case pr.Draft:
		return reviewDraft
	case pr.Mergeability == domain.MergeConflicting:
		return reviewMergeConflict
	default:
		return reviewEligible
	}
}

// Plan computes per-PR review work from the currently observed PRs and existing
// review runs for explicit triggers and the API read model.
func Plan(prs []domain.PullRequest, runs []domain.ReviewRun) []PRReviewState {
	latest := latestRunsByPRAndSHA(runs)
	reviews := make([]PRReviewState, 0, len(prs))
	for _, pr := range prs {
		review := PRReviewState{
			PRURL:     pr.URL,
			PRNumber:  pr.Number,
			Title:     pr.Title,
			TargetSHA: pr.HeadSHA,
			Status:    ReviewStateNeedsReview,
		}
		if run, ok := latestCompletedRun(runs, review.PRURL, review.TargetSHA, false); ok {
			review.PreviousRun = &run
		}
		if prReviewIneligibility(pr) != reviewEligible {
			review.Status = ReviewStateIneligible
			if run, ok := latest[review.PRURL+"\x00"+review.TargetSHA]; ok {
				review.LatestRun = &run
			}
			reviews = append(reviews, review)
			continue
		}
		if run, ok := latest[review.PRURL+"\x00"+review.TargetSHA]; ok {
			review.LatestRun = &run
			switch {
			case run.Status == domain.ReviewRunRunning:
				review.Status = ReviewStateRunning
			case run.Verdict == domain.VerdictApproved && reviewCompleted(run.Status):
				review.Status = ReviewStateUpToDate
			case run.Verdict == domain.VerdictChangesRequested:
				review.Status = ReviewStateChangesRequested
			case run.Status == domain.ReviewRunFailed:
				switch run.Body {
				case reviewerIdleTurnStalled, reviewerWaitingTurnStalled, reviewerBlockedTurnStalled, reviewerPickupExpired, reviewerRunExpired, domain.ReviewRunSkipped:
					review.Stalled = true
					// A stalled rerun cannot lift an outstanding request for changes.
					if prior, ok := latestCompletedRun(runs, review.PRURL, review.TargetSHA, true); ok {
						review.PreviousRun = &prior
					}
				}
				review.Status = ReviewStateNeedsReview
			default:
				review.Status = ReviewStateNeedsReview
			}
		}
		reviews = append(reviews, review)
	}
	sort.SliceStable(reviews, func(i, j int) bool {
		if reviews[i].PRNumber != reviews[j].PRNumber {
			return reviews[i].PRNumber < reviews[j].PRNumber
		}
		return reviews[i].PRURL < reviews[j].PRURL
	})
	return reviews
}

// PlanAuto is the planner for every automatic review path.
func PlanAuto(prs []domain.PullRequest, runs []domain.ReviewRun) []PRReviewState {
	return Plan(prs, runs)
}

func reviewCompleted(status domain.ReviewRunStatus) bool {
	return status == domain.ReviewRunComplete || status == domain.ReviewRunDelivered
}

func latestCompletedRun(runs []domain.ReviewRun, prURL, targetSHA string, sameHead bool) (domain.ReviewRun, bool) {
	if prURL == "" || targetSHA == "" {
		return domain.ReviewRun{}, false
	}
	var latest domain.ReviewRun
	found := false
	for _, run := range runs {
		if run.PRURL != prURL || run.TargetSHA == "" || (run.TargetSHA == targetSHA) != sameHead {
			continue
		}
		if !reviewCompleted(run.Status) {
			continue
		}
		if run.Verdict != domain.VerdictApproved && run.Verdict != domain.VerdictChangesRequested {
			continue
		}
		if !found || run.CreatedAt.After(latest.CreatedAt) {
			latest = run
			found = true
		}
	}
	return latest, found
}

// latestRunsByPRAndSHA picks the authoritative run per PR head: the newest
// running pass while any reviewer is still working on that head, otherwise the
// newest pass. Several reviewers may review one head at once, so a reviewer that
// finished first must not hide one that is still running.
func latestRunsByPRAndSHA(runs []domain.ReviewRun) map[string]domain.ReviewRun {
	latest := make(map[string]domain.ReviewRun)
	for _, run := range runs {
		if run.PRURL == "" || run.TargetSHA == "" {
			continue
		}
		key := run.PRURL + "\x00" + run.TargetSHA
		existing, ok := latest[key]
		if !ok {
			latest[key] = run
			continue
		}
		runRunning := run.Status == domain.ReviewRunRunning
		existingRunning := existing.Status == domain.ReviewRunRunning
		if runRunning != existingRunning {
			if runRunning {
				latest[key] = run
			}
			continue
		}
		if run.CreatedAt.After(existing.CreatedAt) {
			latest[key] = run
		}
	}
	return latest
}
