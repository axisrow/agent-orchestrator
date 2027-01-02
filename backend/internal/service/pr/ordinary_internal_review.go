package pr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type ordinaryReviewStore interface {
	ListReviewRunsBySession(context.Context, domain.SessionID) ([]domain.ReviewRun, error)
	GetReviewByID(context.Context, string) (domain.Review, bool, error)
}

// ordinaryProviderReviewPermits preserves real GitHub approval requirements.
// An internal AO verdict may supplement provider NONE, never a provider
// required/unknown/changes-requested decision or stale provider approval.
func ordinaryProviderReviewPermits(fresh ports.SCMObservation, review ports.SCMReviewObservation) bool {
	if fresh.Provider != "github" || fresh.Review.Partial || fresh.Review.Error != nil || review.Partial || review.Error != nil ||
		fresh.Review.Decision != review.Decision {
		return false
	}
	switch domain.ReviewDecision(review.Decision) {
	case domain.ReviewNone:
		return true
	case domain.ReviewApproved:
		for _, summary := range review.Reviews {
			if summary.ID != "" && summary.State == string(domain.ReviewApproved) && summary.TargetSHA == fresh.PR.HeadSHA {
				return true
			}
		}
		return false
	default:
		return false
	}
}

// ordinaryInternalReviewCheck reads the native durable AO ReviewRun and its
// linked reviewer row. This is operational evidence only: the current schema
// does not record an authenticated historical submitter or per-run launch ID.
// It never impersonates a GitHub approval or bypasses required checks.
func (s *ActionService) ordinaryInternalReviewCheck(ctx context.Context, tracked domain.PullRequest, subject domain.WorkflowCheckSubject, fresh ports.SCMObservation, providerReview ports.SCMReviewObservation, published map[string]bool, policy *ordinaryStoredQAPolicy) domain.WorkflowCheckResult {
	blocked := func(reason string) domain.WorkflowCheckResult {
		return checkResult(checkReview, domain.WorkflowCheckBlocked, reason)
	}
	if policy == nil || !policy.Enabled || !policy.InternalReview || !ordinaryRecordedGrantMatches(policy, policy.Grant) || policy.Grant.Subject != subject ||
		!ordinaryProviderReviewPermits(fresh, providerReview) || !readyToMerge(fresh, providerReview, published) {
		return blocked("ao_review_policy_or_provider_unverified")
	}
	store, ok := s.store.(ordinaryReviewStore)
	if !ok {
		return blocked("ao_review_store_unavailable")
	}
	worker, found, err := s.store.GetSession(ctx, tracked.SessionID)
	if err != nil || !found || worker.ID != tracked.SessionID || worker.ID != policy.Grant.WorkerID ||
		string(worker.ProjectID) != policy.Grant.ProjectID || worker.CreatedAt.IsZero() || !worker.CreatedAt.Equal(policy.Grant.WorkerCreatedAt) ||
		worker.Kind != domain.KindWorker || worker.ReviewOnly || !automaticImplementationRole(worker.Metadata.TaskRole) {
		return blocked("ao_review_worker_unverified")
	}
	project, found, err := s.store.GetProject(ctx, string(worker.ProjectID))
	if err != nil || !found || project.ID != string(worker.ProjectID) || !project.ArchivedAt.IsZero() {
		return blocked("ao_review_worker_unverified")
	}
	runs, err := store.ListReviewRunsBySession(ctx, worker.ID)
	if err != nil {
		return blocked("ao_review_store_unavailable")
	}
	seen := map[string]bool{}
	var latest *domain.ReviewRun
	ambiguous := false
	for _, run := range runs {
		if run.ID == "" || seen[run.ID] {
			return blocked("ao_review_run_ambiguous")
		}
		seen[run.ID] = true
		if run.PRURL != tracked.URL {
			continue
		}
		if run.TargetSHA != subject.HeadSHA {
			if strings.EqualFold(strings.TrimSpace(run.TargetSHA), subject.HeadSHA) {
				return blocked("ao_review_run_ambiguous")
			}
			continue
		}
		if run.SessionID != worker.ID || run.CreatedAt.IsZero() {
			return blocked("ao_review_run_ambiguous")
		}
		if latest == nil || run.CreatedAt.After(latest.CreatedAt) {
			candidateRun := run
			latest, ambiguous = &candidateRun, false
		} else if run.CreatedAt.Equal(latest.CreatedAt) {
			ambiguous = true
		}
	}
	if latest == nil || ambiguous || latest.Status != domain.ReviewRunComplete {
		return blocked("ao_review_current_run_unverified")
	}
	run := *latest
	// A later approval does not resolve an earlier same-head review from
	// another reviewer, nor any active/contradictory run. The ordinary
	// one-reviewer policy has no cross-review supersession receipt. Only
	// definite failed/cancelled attempts with no verdict are non-evidence.
	for _, other := range runs {
		if other.ID == run.ID || other.PRURL != tracked.URL || other.TargetSHA != subject.HeadSHA {
			continue
		}
		if (other.Status == domain.ReviewRunFailed || other.Status == domain.ReviewRunCancelled) && other.Verdict == domain.VerdictNone {
			continue
		}
		return blocked("ao_review_same_head_unresolved")
	}
	if run.Verdict == domain.VerdictChangesRequested {
		return checkResult(checkReview, domain.WorkflowCheckFail, "ao_review_changes_requested", run.ID)
	}
	now := s.clock()
	if run.Verdict != domain.VerdictApproved || run.ReviewID == "" || run.ReviewID == string(worker.ID) || !run.Harness.IsKnown() || strings.TrimSpace(run.Body) == "" ||
		run.CreatedAt.Before(worker.CreatedAt) || run.CreatedAt.After(now) ||
		run.StartedAt == nil || run.StartedAt.Before(run.CreatedAt) || run.StartedAt.After(now) {
		return blocked("ao_review_current_approval_unverified")
	}
	switch run.TriggerSource {
	case domain.ReviewTriggerManual, domain.ReviewTriggerAgent, domain.ReviewTriggerAuto:
	default:
		return blocked("ao_review_current_approval_unverified")
	}
	reviewer, found, err := store.GetReviewByID(ctx, run.ReviewID)
	if err != nil || !found || reviewer.ID != run.ReviewID || reviewer.SessionID != worker.ID ||
		reviewer.ProjectID != worker.ProjectID || reviewer.PRURL != tracked.URL || reviewer.Harness != run.Harness || reviewer.IsArchived ||
		reviewer.CreatedAt.IsZero() || reviewer.CreatedAt.Before(worker.CreatedAt) || reviewer.CreatedAt.After(run.CreatedAt) {
		return blocked("ao_review_linked_reviewer_unverified")
	}
	switch reviewer.InterfaceMode {
	case domain.ReviewerInterfaceChat:
		if reviewer.ControllerGeneration == "" || reviewer.ProviderConversationID == "" {
			return blocked("ao_review_linked_reviewer_unverified")
		}
	case domain.ReviewerInterfaceTUI:
		if reviewer.ReviewerLaunchID == "" {
			return blocked("ao_review_linked_reviewer_unverified")
		}
	default:
		return blocked("ao_review_linked_reviewer_unverified")
	}
	// Include stable current reviewer identity and exact submitted verdict/body
	// in the recheck digest, not a fictional authenticated or GitHub receipt.
	encoded, err := json.Marshal(struct {
		RunID, ReviewerID, PRURL, Head, Harness, Body, WorkerID, ProjectID, Revision string
		ReviewerLaunch, Conversation, ControllerGeneration                           string
		WorkerCreated, ReviewerCreated, RunCreated, RunStarted                       time.Time
		Findings                                                                     []domain.ReviewFinding
	}{run.ID, reviewer.ID, run.PRURL, run.TargetSHA, string(run.Harness), run.Body, string(worker.ID), string(worker.ProjectID), policy.Grant.Revision,
		reviewer.ReviewerLaunchID, reviewer.ProviderConversationID, reviewer.ControllerGeneration, worker.CreatedAt.UTC(), reviewer.CreatedAt.UTC(),
		run.CreatedAt.UTC(), run.StartedAt.UTC(), run.Findings})
	if err != nil {
		return blocked("ao_review_current_approval_unverified")
	}
	digest := sha256.Sum256(encoded)
	return checkResult(checkReview, domain.WorkflowCheckPass, "ao_review_recorded_operational", run.ID, "recorded-review:"+hex.EncodeToString(digest[:]))
}
