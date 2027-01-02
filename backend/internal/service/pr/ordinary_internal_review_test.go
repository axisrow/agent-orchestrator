package pr

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type ordinaryReviewFixtureStore struct {
	*fakeActionStore
	worker   domain.SessionRecord
	project  domain.ProjectRecord
	reviewer domain.Review
	runs     []domain.ReviewRun
}

func (s *ordinaryReviewFixtureStore) GetSession(_ context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	return s.worker, s.worker.ID == id, nil
}
func (s *ordinaryReviewFixtureStore) GetProject(_ context.Context, id string) (domain.ProjectRecord, bool, error) {
	return s.project, s.project.ID == id, nil
}
func (s *ordinaryReviewFixtureStore) ListReviewRunsBySession(context.Context, domain.SessionID) ([]domain.ReviewRun, error) {
	return s.runs, nil
}
func (s *ordinaryReviewFixtureStore) GetReviewByID(_ context.Context, id string) (domain.Review, bool, error) {
	return s.reviewer, s.reviewer.ID == id, nil
}

func ordinaryReviewFixture() (*ActionService, *ordinaryReviewFixtureStore, domain.PullRequest, domain.WorkflowCheckSubject, ports.SCMObservation, ports.SCMReviewObservation, *ordinaryStoredQAPolicy) {
	now := time.Date(2027, 1, 2, 1, 0, 0, 0, time.UTC)
	pr, scm := mergeableActionFixture()
	pr.SessionID = "worker"
	pr.ProviderID = "fixture-pr"
	pr.BaseSHA = strings.Repeat("b", 40)
	pr.TargetBranch = "main"
	worker := domain.SessionRecord{ID: pr.SessionID, ProjectID: "project", Kind: domain.KindWorker, CreatedAt: now.Add(-2 * time.Hour)}
	project := domain.ProjectRecord{ID: "project"}
	reviewer := domain.Review{ID: "reviewer", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerClaudeCode,
		PRURL: pr.URL, ReviewerLaunchID: "review-launch", InterfaceMode: domain.ReviewerInterfaceTUI, CreatedAt: now.Add(-90 * time.Minute)}
	started := now.Add(-30 * time.Minute)
	run := domain.ReviewRun{ID: "run", ReviewID: reviewer.ID, SessionID: worker.ID, Harness: reviewer.Harness, TriggerSource: domain.ReviewTriggerAuto,
		PRURL: pr.URL, TargetSHA: pr.HeadSHA, Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, Body: "synthetic review evidence",
		CreatedAt: now.Add(-time.Hour), StartedAt: &started}
	store := &ordinaryReviewFixtureStore{fakeActionStore: &fakeActionStore{pr: pr, ok: true}, worker: worker, project: project, reviewer: reviewer, runs: []domain.ReviewRun{run}}
	svc := &ActionService{store: store, clock: func() time.Time { return now }}
	subject := domain.WorkflowCheckSubject{Provider: pr.Provider, Host: pr.Host, Repository: pr.Repo, ProviderPRID: pr.ProviderID, PRURL: pr.URL, Number: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, TargetBranch: pr.TargetBranch}
	fresh := scm.observation
	fresh.Provider = "github"
	fresh.Review.Decision = string(domain.ReviewNone)
	providerReview := ports.SCMReviewObservation{Decision: string(domain.ReviewNone)}
	policy := &ordinaryStoredQAPolicy{Enabled: true, InternalReview: true, Grant: automaticMergeOwnerGrant{Enabled: true, AllowExpectedHeadOnly: true, OwnerID: "owner", ProjectID: project.ID, WorkerID: worker.ID, WorkerCreatedAt: worker.CreatedAt, RepositoryID: "repo-id", Revision: "policy", Subject: subject}}
	return svc, store, pr, subject, fresh, providerReview, policy
}

func TestOrdinaryInternalReviewEvidence(t *testing.T) {
	for _, name := range []string{"exact", "disabled", "strict default", "provider required", "provider changes", "provider partial", "provider mismatch", "provider stale approval", "provider uppercase approval", "provider exact approval", "provider failing CI", "missing run", "stale head", "legacy alias", "duplicate", "same-time ambiguity", "newer running", "older distinct running", "older distinct changes", "older distinct approval", "older failed attempt", "older cancelled attempt", "changes requested", "foreign PR", "wrong worker", "self reviewer identity", "reused worker", "reused reviewer", "wrong project", "wrong harness", "missing launch", "archived reviewer", "missing pickup", "native chat", "changed report"} {
		t.Run(name, func(t *testing.T) {
			svc, store, pr, subject, fresh, providerReview, policy := ordinaryReviewFixture()
			run := &store.runs[0]
			switch name {
			case "disabled":
				policy.Enabled = false
			case "strict default":
				policy.InternalReview = false
			case "provider required":
				fresh.Review.Decision = "required"
				providerReview.Decision = "required"
			case "provider changes":
				fresh.Review.Decision = string(domain.ReviewChangesRequest)
				providerReview.Decision = fresh.Review.Decision
			case "provider partial":
				providerReview.Partial = true
			case "provider mismatch":
				providerReview.Decision = string(domain.ReviewApproved)
			case "provider stale approval", "provider uppercase approval", "provider exact approval":
				fresh.Review.Decision, providerReview.Decision = string(domain.ReviewApproved), string(domain.ReviewApproved)
				head := pr.HeadSHA
				if name == "provider stale approval" {
					head = strings.Repeat("f", 40)
				}
				if name == "provider uppercase approval" {
					head = strings.ToUpper(head)
				}
				providerReview.Reviews = []ports.SCMReviewSummaryObservation{{ID: "provider-review", State: string(domain.ReviewApproved), TargetSHA: head}}
			case "provider failing CI":
				fresh.CI.Summary = string(domain.CIFailing)
			case "missing run":
				store.runs = nil
			case "stale head":
				run.TargetSHA = strings.Repeat("f", 40)
			case "legacy alias":
				run.TargetSHA = strings.ToUpper(pr.HeadSHA)
			case "duplicate":
				store.runs = append(store.runs, *run)
			case "same-time ambiguity":
				candidateRun := *run
				candidateRun.ID = "other"
				store.runs = append(store.runs, candidateRun)
			case "newer running":
				candidateRun := *run
				candidateRun.ID = "other"
				candidateRun.CreatedAt = candidateRun.CreatedAt.Add(time.Second)
				candidateRun.Status = domain.ReviewRunRunning
				store.runs = append(store.runs, candidateRun)
			case "older distinct running", "older distinct changes", "older distinct approval", "older failed attempt", "older cancelled attempt":
				candidateRun := *run
				candidateRun.ID, candidateRun.ReviewID, candidateRun.Harness = "older-run", "other-reviewer", domain.ReviewerCodex
				candidateRun.CreatedAt = candidateRun.CreatedAt.Add(-time.Second)
				switch name {
				case "older distinct running":
					candidateRun.Status, candidateRun.Verdict = domain.ReviewRunRunning, domain.VerdictNone
				case "older distinct changes":
					candidateRun.Verdict = domain.VerdictChangesRequested
				case "older failed attempt":
					candidateRun.Status, candidateRun.Verdict = domain.ReviewRunFailed, domain.VerdictNone
				case "older cancelled attempt":
					candidateRun.Status, candidateRun.Verdict = domain.ReviewRunCancelled, domain.VerdictNone
				}
				store.runs = append(store.runs, candidateRun)
			case "changes requested":
				run.Verdict = domain.VerdictChangesRequested
			case "foreign PR":
				run.PRURL += "other"
			case "wrong worker":
				run.SessionID = "other"
			case "self reviewer identity":
				run.ReviewID = string(store.worker.ID)
				store.reviewer.ID = run.ReviewID
			case "reused worker":
				store.worker.CreatedAt = run.CreatedAt.Add(time.Second)
				policy.Grant.WorkerCreatedAt = store.worker.CreatedAt
			case "reused reviewer":
				store.reviewer.CreatedAt = run.CreatedAt.Add(time.Second)
			case "wrong project":
				store.reviewer.ProjectID = "other"
			case "wrong harness":
				store.reviewer.Harness = domain.ReviewerCodex
			case "missing launch":
				store.reviewer.ReviewerLaunchID = ""
			case "archived reviewer":
				store.reviewer.IsArchived = true
			case "missing pickup":
				run.StartedAt = nil
			case "native chat":
				store.reviewer.InterfaceMode = domain.ReviewerInterfaceChat
				store.reviewer.ReviewerLaunchID = ""
				store.reviewer.ControllerGeneration = "generation"
				store.reviewer.ProviderConversationID = "conversation"
			}
			got := svc.ordinaryInternalReviewCheck(t.Context(), pr, subject, fresh, providerReview, nil, policy)
			if name == "exact" || name == "native chat" || name == "changed report" || name == "provider exact approval" || name == "older failed attempt" || name == "older cancelled attempt" {
				if got.State != domain.WorkflowCheckPass || got.Reason != "ao_review_recorded_operational" || len(got.EvidenceIDs) != 2 || !strings.HasPrefix(got.EvidenceIDs[1], "recorded-review:") {
					t.Fatalf("bad ordinary review evidence: %+v", got)
				}
				if name == "changed report" {
					run.Body = "different"
					again := svc.ordinaryInternalReviewCheck(t.Context(), pr, subject, fresh, providerReview, nil, policy)
					if again.State != domain.WorkflowCheckPass || again.EvidenceIDs[1] == got.EvidenceIDs[1] {
						t.Fatal("changed report retained previous digest")
					}
				}
			} else if got.State == domain.WorkflowCheckPass {
				t.Fatalf("unverified internal review passed: %+v", got)
			}
		})
	}
}

func TestOrdinaryInternalReviewFiftyDistinctHeadIterations(t *testing.T) {
	for _, count := range []int{0, 1, 5, 50} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			svc, store, pr, subject, fresh, providerReview, policy := ordinaryReviewFixture()
			initial := store.runs[0]
			store.runs = nil
			for i := 0; i <= count; i++ {
				pr.HeadSHA = fmt.Sprintf("%040x", i+1)
				subject.HeadSHA = pr.HeadSHA
				fresh.PR.HeadSHA = pr.HeadSHA
				fresh.CI.HeadSHA = pr.HeadSHA
				policy.Grant.Subject = subject
				// Old approved results arrive out of order after the new head.
				if i > 0 {
					old := initial
					old.ID = fmt.Sprintf("old-%d", i)
					old.TargetSHA = fmt.Sprintf("%040x", i)
					old.CreatedAt = old.CreatedAt.Add(time.Duration(i) * time.Second)
					store.runs = append([]domain.ReviewRun{old}, store.runs...)
				}
				if got := svc.ordinaryInternalReviewCheck(t.Context(), pr, subject, fresh, providerReview, nil, policy); got.State == domain.WorkflowCheckPass {
					t.Fatalf("old approval admitted new head %d", i)
				}
				run := initial
				run.ID = fmt.Sprintf("run-%d", i)
				run.TargetSHA = pr.HeadSHA
				run.CreatedAt = run.CreatedAt.Add(time.Duration(i) * time.Second)
				run.Verdict = domain.VerdictChangesRequested
				if i == count {
					run.Verdict = domain.VerdictApproved
				}
				store.runs = append(store.runs, run)
				got := svc.ordinaryInternalReviewCheck(t.Context(), pr, subject, fresh, providerReview, nil, policy)
				if (got.State == domain.WorkflowCheckPass) != (i == count) {
					t.Fatalf("iteration %d: %+v", i, got)
				}
			}
		})
	}
}
