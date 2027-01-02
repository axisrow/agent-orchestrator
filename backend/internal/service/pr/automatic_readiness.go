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
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
)

const (
	checkSCM    domain.WorkflowCheckKind = "scm_readiness"
	checkReview domain.WorkflowCheckKind = "independent_review"
	checkQA     domain.WorkflowCheckKind = "independent_qa"
)

// QAReportReceipt is returned only by an internal trusted report verifier.
// It binds the authenticated QA submitter to the existing durable run. The
// receipt ID is evidence, not a token; the existing QASessionID is not itself
// proof that the assigned QA worker submitted the report.
type QAReportReceipt struct {
	ID, RunID, PRURL, TargetSHA string
	WorkerID, QASessionID       domain.SessionID
	Verdict                     domain.QAVerdict
}

// QAReportVerifier checks authenticated provenance of the exact persisted
// report (including its scenarios). There is deliberately no default verifier
// and no HTTP/CLI parameter for this interface. Legacy QA submissions do not
// prove caller identity and must not be used by an automatic merge.
type QAReportVerifier interface {
	VerifyQAReport(context.Context, domain.QARun) (QAReportReceipt, error)
}

// ReviewApprovalReceipt attests that the exact provider approval belongs to
// an independently authorized reviewer. A distinct login or provider aggregate
// APPROVED alone cannot establish that authorization for this head.
type ReviewApprovalReceipt struct {
	ID, ReviewID, Reviewer string
	Subject                domain.WorkflowCheckSubject
}

// ReviewApprovalVerifier is an internal trusted authority adapter. The current
// provider summary exposes login/type, not membership or review permission;
// without trusted verification the automatic check remains blocked.
type ReviewApprovalVerifier interface {
	VerifyReviewApproval(context.Context, domain.WorkflowCheckSubject, ports.SCMReviewSummaryObservation) (ReviewApprovalReceipt, error)
}

// AutomaticCheckVerifiers are daemon-owned dependencies, never caller input.
// There is deliberately no production default for either verifier.
type AutomaticCheckVerifiers struct {
	Review ReviewApprovalVerifier
	QA     QAReportVerifier
}

func checkResult(kind domain.WorkflowCheckKind, state domain.WorkflowCheckState, reason string, evidence ...string) domain.WorkflowCheckResult {
	return domain.WorkflowCheckResult{Kind: kind, State: state, Reason: reason, EvidenceIDs: evidence}
}

// EvaluateAutomaticMergeChecks reads authoritative SCM and durable QA facts
// using the existing ActionService. It never writes, merges, enqueues, or
// changes manual Merge. Its result is input to a future scoped workflow/intent
// boundary, not a replacement for owner authority or provider protection.
func (s *ActionService) EvaluateAutomaticMergeChecks(ctx context.Context, request MergeRequest, verifiers AutomaticCheckVerifiers) domain.WorkflowCheckSet {
	return s.evaluateAutomaticMergeChecks(ctx, request, verifiers, nil)
}

// ordinaryStoredQAPolicy is supplied only by the daemon-owned, explicitly
// enabled project policy. It is not a request option or an authenticated QA
// receipt; repository identity and owner grant must still be verified by the
// dispatch controller. No production issuer is wired by this read-only slice.
type ordinaryStoredQAPolicy struct {
	Enabled                bool
	InternalReview         bool // explicitly configured ordinary AO evidence, not provider APPROVED
	RequireOwnerAuthorship bool // first production scope only, never automatic for foreign PRs
	Grant                  automaticMergeOwnerGrant
}

func (s *ActionService) evaluateOrdinaryAutomaticMergeChecks(ctx context.Context, request MergeRequest, review ReviewApprovalVerifier, policy *ordinaryStoredQAPolicy) domain.WorkflowCheckSet {
	return s.evaluateAutomaticMergeChecks(ctx, request, AutomaticCheckVerifiers{Review: review}, policy)
}

func (s *ActionService) evaluateAutomaticMergeChecks(ctx context.Context, request MergeRequest, verifiers AutomaticCheckVerifiers, recorded *ordinaryStoredQAPolicy) domain.WorkflowCheckSet {
	subject := domain.WorkflowCheckSubject{PRURL: request.PRURL, HeadSHA: request.ExpectedHeadSHA}
	result := domain.WorkflowCheckSet{Subject: subject}
	blocked := func(reason string) domain.WorkflowCheckSet {
		result.Checks = []domain.WorkflowCheckResult{
			checkResult(checkSCM, domain.WorkflowCheckBlocked, reason),
			checkResult(checkReview, domain.WorkflowCheckBlocked, "subject_unverified"),
			checkResult(checkQA, domain.WorkflowCheckBlocked, "qa_pass_required_subject_unverified"),
		}
		return result
	}
	number, err := parsePRNumber(request.PRID)
	if err != nil || request.PRURL == "" || strings.TrimSpace(request.PRURL) != request.PRURL || !reviewcore.ValidImmutableHead(subject.HeadSHA) || s.store == nil || s.reader == nil {
		return blocked("invalid_or_unavailable_subject")
	}
	tracked, ok, err := s.store.GetPR(ctx, request.PRURL)
	if err != nil || !ok || tracked.URL != request.PRURL || tracked.Number != number || tracked.HeadSHA != subject.HeadSHA || !reviewcore.ValidImmutableHead(tracked.BaseSHA) ||
		tracked.TargetBranch == "" || strings.TrimSpace(tracked.TargetBranch) != tracked.TargetBranch {
		return blocked("tracked_head_unverified")
	}
	repo, ok := scmRepoForPR(tracked)
	if !ok || tracked.Provider == "" || tracked.Provider != repo.Provider || tracked.Host == "" || tracked.Host != repo.Host ||
		tracked.ProviderID == "" || strings.TrimSpace(tracked.ProviderID) != tracked.ProviderID || strings.TrimSpace(tracked.Repo) != tracked.Repo {
		return blocked("repository_identity_unverified")
	}
	ref := ports.SCMPRRef{Repo: repo, Number: tracked.Number, URL: tracked.URL}
	started := s.clock()
	fresh, review, err := s.fetchMergeReadiness(ctx, ref)
	checkedAt := s.clock()
	result.CheckedAt = checkedAt
	// Direct GitHub ActionService reads are synchronous and authoritative
	// but the observer normally stamps ObservedAt only when persisting them.
	// Use the local read completion; reject a supplied stale/future stamp.
	if started.IsZero() || checkedAt.Before(started) || err != nil || !fresh.Fetched || fresh.Error != nil || fresh.PR.Number != number ||
		fresh.Provider != repo.Provider || fresh.Host != repo.Host || fresh.Repo != repo.Repo ||
		fresh.PR.ProviderID != tracked.ProviderID || fresh.PR.URL != tracked.URL ||
		fresh.PR.HeadSHA != subject.HeadSHA || fresh.PR.BaseSHA != tracked.BaseSHA || fresh.PR.TargetBranch != tracked.TargetBranch ||
		(fresh.PR.BaseRepo != "" && fresh.PR.BaseRepo != tracked.Repo) ||
		(!fresh.ObservedAt.IsZero() && (fresh.ObservedAt.Before(started) || fresh.ObservedAt.After(checkedAt))) {
		return blocked("current_provider_subject_unverified")
	}
	result.Subject = domain.WorkflowCheckSubject{
		Provider: fresh.Provider, Host: fresh.Host, Repository: fresh.Repo, ProviderPRID: fresh.PR.ProviderID,
		PRURL: fresh.PR.URL, Number: fresh.PR.Number, HeadSHA: subject.HeadSHA, BaseSHA: fresh.PR.BaseSHA, TargetBranch: fresh.PR.TargetBranch,
	}
	published, err := s.publishedReviewIDs(ctx, tracked.URL)
	switch {
	case recorded != nil && recorded.RequireOwnerAuthorship && !ordinaryOwnerAuthorship(recorded.Grant.OwnerID, tracked, fresh):
		result.Checks = append(result.Checks, checkResult(checkSCM, domain.WorkflowCheckBlocked, "owner_authorship_unverified"))
	case err != nil || fresh.CI.Partial || review.Partial || fresh.Review.Partial || review.Error != nil || fresh.Review.Error != nil:
		result.Checks = append(result.Checks, checkResult(checkSCM, domain.WorkflowCheckBlocked, "scm_evidence_incomplete"))
	case tracked.Draft || tracked.Merged || tracked.Closed || fresh.PR.Draft || fresh.PR.Merged || fresh.PR.Closed:
		result.Checks = append(result.Checks, checkResult(checkSCM, domain.WorkflowCheckFail, "pr_not_open_ready"))
	case fresh.CI.HeadSHA != subject.HeadSHA:
		result.Checks = append(result.Checks, checkResult(checkSCM, domain.WorkflowCheckBlocked, "ci_not_verified"))
	case fresh.CI.Summary == string(domain.CIFailing):
		result.Checks = append(result.Checks, checkResult(checkSCM, domain.WorkflowCheckFail, "ci_failed"))
	case fresh.CI.Summary != string(domain.CIPassing):
		result.Checks = append(result.Checks, checkResult(checkSCM, domain.WorkflowCheckBlocked, "ci_not_verified"))
	case !fresh.Mergeability.Mergeable || fresh.Mergeability.Conflict || fresh.Mergeability.BehindBase ||
		len(fresh.Mergeability.Blockers) != 0 || !(domain.MergeReadiness{
		CI: domain.CIState(fresh.CI.Summary), Review: domain.ReviewApproved,
		Mergeability:       domain.Mergeability(fresh.Mergeability.State),
		UnresolvedComments: hasUnresolvedHumanComments(review.Threads, published),
	}).ReadyToMerge():
		result.Checks = append(result.Checks, checkResult(checkSCM, domain.WorkflowCheckBlocked, "merge_preconditions_not_met"))
	default:
		result.Checks = append(result.Checks, checkResult(checkSCM, domain.WorkflowCheckPass, "scm_verified"))
	}
	var reviewed domain.WorkflowCheckResult
	if recorded != nil && recorded.InternalReview {
		reviewed = s.ordinaryInternalReviewCheck(ctx, tracked, result.Subject, fresh, review, published, recorded)
	} else {
		reviewed = independentReviewCheck(ctx, result.Subject, fresh, review, s.clock(), verifiers.Review)
	}
	result.Checks = append(result.Checks, reviewed,
		s.independentQACheck(ctx, tracked, result.Subject.HeadSHA, verifiers.QA, recorded, result.Subject))
	return result
}

// This compares the fresh provider author and stored exact PR against the
// explicitly scoped owner login. The independent REST preview additionally
// verifies the immutable author ID against the authenticated account.
func ordinaryOwnerAuthorship(owner string, tracked domain.PullRequest, fresh ports.SCMObservation) bool {
	return owner != "" && strings.TrimSpace(owner) == owner && tracked.Author == owner && fresh.PR.Author == owner
}

func independentReviewCheck(ctx context.Context, subject domain.WorkflowCheckSubject, fresh ports.SCMObservation, review ports.SCMReviewObservation, now time.Time, verifier ReviewApprovalVerifier) domain.WorkflowCheckResult {
	if review.Partial || fresh.Review.Partial || review.Error != nil || fresh.Review.Error != nil ||
		strings.TrimSpace(fresh.PR.Author) == "" || fresh.Provider != "github" {
		return checkResult(checkReview, domain.WorkflowCheckBlocked, "review_evidence_unverified")
	}
	if review.Decision == string(domain.ReviewChangesRequest) || fresh.Review.Decision == string(domain.ReviewChangesRequest) {
		return checkResult(checkReview, domain.WorkflowCheckFail, "review_changes_requested")
	}
	if review.Decision != string(domain.ReviewApproved) || fresh.Review.Decision != string(domain.ReviewApproved) {
		return checkResult(checkReview, domain.WorkflowCheckBlocked, "exact_head_approval_required")
	}
	// The provider adapter returns only the latest 20 summaries. A different
	// author and exact current head must be present in that visible evidence.
	// An equally timed or newer decisive review by that author makes an older
	// approval ambiguous; never select it as proof.
	seen := make(map[string]bool, len(review.Reviews))
	for _, summary := range review.Reviews {
		if summary.ID == "" || seen[summary.ID] {
			return checkResult(checkReview, domain.WorkflowCheckBlocked, "review_evidence_unverified")
		}
		seen[summary.ID] = true
	}
	candidateFound := false
	for _, approval := range review.Reviews {
		if approval.State != string(domain.ReviewApproved) || approval.ID == "" ||
			strings.TrimSpace(approval.Author) == "" || strings.EqualFold(strings.TrimSpace(approval.Author), strings.TrimSpace(fresh.PR.Author)) ||
			approval.TargetSHA != subject.HeadSHA || approval.SubmittedAt.IsZero() || approval.SubmittedAt.After(now) {
			continue
		}
		superseded := false
		for _, other := range review.Reviews {
			if other.ID != approval.ID && strings.EqualFold(strings.TrimSpace(other.Author), strings.TrimSpace(approval.Author)) &&
				(other.State == string(domain.ReviewApproved) || other.State == string(domain.ReviewChangesRequest)) &&
				(other.SubmittedAt.IsZero() || !other.SubmittedAt.Before(approval.SubmittedAt)) {
				superseded = true
				break
			}
		}
		if superseded {
			continue
		}
		candidateFound = true
		if verifier == nil {
			continue
		}
		receipt, err := verifier.VerifyReviewApproval(ctx, subject, approval)
		if err == nil && receipt.ID != "" && receipt.ReviewID == approval.ID &&
			strings.EqualFold(strings.TrimSpace(receipt.Reviewer), strings.TrimSpace(approval.Author)) && receipt.Subject == subject {
			return checkResult(checkReview, domain.WorkflowCheckPass, "exact_head_independent_approval", approval.ID, receipt.ID)
		}
	}
	if candidateFound {
		return checkResult(checkReview, domain.WorkflowCheckBlocked, "review_authority_unverified")
	}
	return checkResult(checkReview, domain.WorkflowCheckBlocked, "exact_head_independent_approval_required")
}

func (s *ActionService) independentQACheck(ctx context.Context, tracked domain.PullRequest, head string, verifier QAReportVerifier, recorded *ordinaryStoredQAPolicy, subject domain.WorkflowCheckSubject) domain.WorkflowCheckResult {
	blocked := func(reason string, evidence ...string) domain.WorkflowCheckResult {
		return checkResult(checkQA, domain.WorkflowCheckBlocked, reason, evidence...)
	}
	if tracked.SessionID == "" {
		return blocked("qa_pass_required_worker_unmapped")
	}
	worker, ok, err := s.store.GetSession(ctx, tracked.SessionID)
	if err != nil || !ok || worker.ID != tracked.SessionID || worker.ProjectID == "" ||
		worker.Kind != domain.KindWorker || worker.ReviewOnly || worker.Metadata.TaskRole == domain.TaskRoleQA {
		return blocked("qa_pass_required_worker_unverified")
	}
	project, ok, err := s.store.GetProject(ctx, string(worker.ProjectID))
	if err != nil || !ok || project.ID != string(worker.ProjectID) || !project.ArchivedAt.IsZero() {
		return blocked("qa_pass_required_project_unverified")
	}
	if qacore.Mode(project.Config.QAMode) != qacore.ModeManual && qacore.Mode(project.Config.QAMode) != qacore.ModeAuto {
		return blocked("qa_pass_required_disabled")
	}
	runs, err := s.store.ListQARunsBySession(ctx, worker.ID)
	if err != nil {
		return blocked("qa_pass_required_evidence_unavailable")
	}
	// The durable run ID identifies exactly one report. A malformed adapter
	// returning it twice cannot establish which observation is authoritative,
	// even when timestamps or verdicts happen to agree.
	seen := make(map[string]bool, len(runs))
	var latest *domain.QARun
	ambiguous := false
	for _, run := range runs {
		if run.ID != "" {
			if seen[run.ID] {
				return blocked("qa_pass_required_evidence_unverified")
			}
			seen[run.ID] = true
		}
		if run.PRURL != tracked.URL {
			continue
		}
		// Legacy aliases of this exact object must not be used as evidence or
		// hide a contradictory newer run for the same object.
		if run.TargetSHA != head {
			if strings.EqualFold(strings.TrimSpace(run.TargetSHA), head) {
				return blocked("qa_pass_required_evidence_unverified")
			}
			continue
		}
		if run.SessionID != worker.ID {
			return blocked("qa_pass_required_evidence_unverified")
		}
		if latest == nil || run.CreatedAt.After(latest.CreatedAt) {
			candidate := run
			latest, ambiguous = &candidate, false
		} else if run.CreatedAt.Equal(latest.CreatedAt) && run.ID != latest.ID {
			ambiguous = true
		}
	}
	if latest == nil || ambiguous || latest.ID == "" || latest.CreatedAt.IsZero() {
		return blocked("qa_pass_required_current_head")
	}
	run := *latest
	if run.Status != domain.ReviewRunComplete || run.FailureReason != "" || run.EndedAt == nil || run.EndedAt.Before(run.CreatedAt) || run.EndedAt.After(s.clock()) {
		return blocked("qa_pass_required_incomplete", run.ID)
	}
	if run.TriggerSource != domain.ReviewTriggerManual && run.TriggerSource != domain.ReviewTriggerAuto {
		return blocked("qa_pass_required_trigger_unverified", run.ID)
	}
	if run.Verdict == domain.QAVerdictFailed {
		return checkResult(checkQA, domain.WorkflowCheckFail, "qa_failed", run.ID)
	}
	if run.Verdict != domain.QAVerdictPassed || len(run.Scenarios) == 0 {
		return blocked("qa_pass_required_not_passed", run.ID)
	}
	for _, scenario := range run.Scenarios {
		if scenario.Outcome != domain.QAVerdictPassed || strings.TrimSpace(scenario.Title) == "" ||
			strings.TrimSpace(scenario.Action) == "" || strings.TrimSpace(scenario.Expected) == "" ||
			strings.TrimSpace(scenario.Actual) == "" || strings.TrimSpace(scenario.Evidence) == "" {
			return blocked("qa_pass_required_report_unverified", run.ID)
		}
	}
	if run.QASessionID == "" || run.QASessionID == worker.ID || (verifier == nil && recorded == nil) {
		return blocked("qa_pass_required_submitter_unverified", run.ID)
	}
	qa, ok, err := s.store.GetSession(ctx, run.QASessionID)
	if err != nil || !ok || qa.ID != run.QASessionID || qa.ProjectID != worker.ProjectID ||
		qa.Kind != domain.KindWorker || !qa.ReviewOnly || qa.Metadata.TaskRole != domain.TaskRoleQA {
		return blocked("qa_pass_required_submitter_unverified", run.ID)
	}
	if recorded != nil {
		grant := recorded.Grant
		if !recorded.Enabled || !grant.Enabled || !grant.AllowExpectedHeadOnly || grant.Subject != subject ||
			grant.ProjectID != string(project.ID) || grant.WorkerID != worker.ID ||
			worker.CreatedAt.IsZero() || !worker.CreatedAt.Equal(grant.WorkerCreatedAt) || worker.CreatedAt.After(run.CreatedAt) ||
			qa.CreatedAt.IsZero() || qa.CreatedAt.Before(run.CreatedAt) || qa.CreatedAt.After(*run.EndedAt) ||
			!automaticImplementationRole(worker.Metadata.TaskRole) ||
			!validPreparedMergeText(grant.OwnerID) || !validPreparedMergeText(grant.RepositoryID) || !validPreparedMergeText(grant.Revision) {
			return blocked("qa_pass_required_recorded_policy_unverified", run.ID)
		}
		// The digest detects a changed persisted report between reads. It is
		// explicitly not a token, signature or proof of the submitting actor.
		encoded, err := json.Marshal(struct {
			Run                          domain.QARun
			ProjectID, PolicyRevision    string
			WorkerCreatedAt, QACreatedAt time.Time
		}{run, string(project.ID), grant.Revision, worker.CreatedAt.UTC(), qa.CreatedAt.UTC()})
		if err != nil {
			return blocked("qa_pass_required_report_unverified", run.ID)
		}
		digest := sha256.Sum256(encoded)
		return checkResult(checkQA, domain.WorkflowCheckPass, "qa_pass_recorded_operational", run.ID, "recorded-qa:"+hex.EncodeToString(digest[:]))
	}
	receipt, err := verifier.VerifyQAReport(ctx, run)
	if err != nil || receipt.ID == "" || receipt.RunID != run.ID || receipt.WorkerID != worker.ID ||
		receipt.QASessionID != qa.ID || receipt.PRURL != run.PRURL ||
		receipt.TargetSHA != head || receipt.Verdict != domain.QAVerdictPassed {
		return blocked("qa_pass_required_submitter_unverified", run.ID)
	}
	return checkResult(checkQA, domain.WorkflowCheckPass, "qa_pass_verified", run.ID, receipt.ID)
}
