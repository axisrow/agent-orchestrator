package pr

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type syntheticQAReportVerifier func(context.Context, domain.QARun) (QAReportReceipt, error)

func (v syntheticQAReportVerifier) VerifyQAReport(ctx context.Context, run domain.QARun) (QAReportReceipt, error) {
	return v(ctx, run)
}

type syntheticReviewApprovalVerifier func(context.Context, domain.WorkflowCheckSubject, ports.SCMReviewSummaryObservation) (ReviewApprovalReceipt, error)

func (v syntheticReviewApprovalVerifier) VerifyReviewApproval(ctx context.Context, subject domain.WorkflowCheckSubject, review ports.SCMReviewSummaryObservation) (ReviewApprovalReceipt, error) {
	return v(ctx, subject, review)
}

// Model changed evidence returned at a subsequent read. SQLite's existing
// uniqueness normally prevents a second judged run; the evaluator must
// nonetheless fail closed if an adapter presents a newer nonpassing receipt.
type automaticRecheckStore struct {
	actionStore
	newer           *domain.QARun
	off             bool
	unmapped        bool
	duplicate       string
	trackedMutation func(*domain.PullRequest)
}

// SQLite requires a real session foreign key for a tracked PR. Simulate an
// adapter returning an unmapped association at the read boundary, never by
// creating an invalid persisted PR row or weakening the database constraint.
func (s automaticRecheckStore) GetPR(ctx context.Context, url string) (domain.PullRequest, bool, error) {
	pr, ok, err := s.actionStore.GetPR(ctx, url)
	if s.unmapped {
		pr.SessionID = ""
	}
	if s.trackedMutation != nil {
		s.trackedMutation(&pr)
	}
	return pr, ok, err
}

func (s automaticRecheckStore) ListQARunsBySession(ctx context.Context, id domain.SessionID) ([]domain.QARun, error) {
	runs, err := s.actionStore.ListQARunsBySession(ctx, id)
	if s.newer != nil {
		runs = append(runs, *s.newer)
	}
	if s.duplicate != "" && len(runs) > 0 {
		duplicate := runs[0]
		if s.duplicate != "exact" {
			duplicate.Verdict = domain.QAVerdictFailed
		}
		if s.duplicate == "failed-first" {
			runs = append([]domain.QARun{duplicate}, runs...)
		} else {
			runs = append(runs, duplicate)
		}
	}
	return runs, err
}

func (s automaticRecheckStore) GetProject(ctx context.Context, id string) (domain.ProjectRecord, bool, error) {
	project, ok, err := s.actionStore.GetProject(ctx, id)
	if s.off {
		project.Config.QAMode = "off"
	}
	return project, ok, err
}

// Real isolated SQLite + fake SCM. The positive trusted verifier is a test
// adapter only: no production receipt verifier is wired and no operation runs.
func TestEvaluateAutomaticMergeChecks(t *testing.T) {
	tests := []struct {
		name, scm, review, qa string
		want                  [3]domain.WorkflowCheckState
	}{
		{"verified", "", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckPass}},
		{"direct provider timestamp unset", "unstamped", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckPass}},
		{"provider timestamp stale", "stale-observation", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"legacy submission", "", "", "unverified", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"recreated implementation worker", "", "", "recreated-worker", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckPass}},
		{"recreated QA worker", "", "", "recreated-qa", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckPass}},
		{"forged receipt", "", "", "forged", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"verifier unavailable", "", "", "verifier-error", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"self assigned QA", "", "", "self", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"stale QA", "", "", "stale", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"foreign PR QA", "", "", "foreign", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"QA disabled", "", "", "off", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"unlinked PR", "", "", "unmapped", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"QA absent", "", "", "absent", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"QA running", "", "", "running", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"QA failed", "", "", "failed", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckFail}},
		{"QA blocked", "", "", "blocked", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"QA malformed", "", "", "malformed", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"review absent", "", "none", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckBlocked, domain.WorkflowCheckPass}},
		{"review stale", "", "stale", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckBlocked, domain.WorkflowCheckPass}},
		{"review self", "", "self", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckBlocked, domain.WorkflowCheckPass}},
		{"review author whitespace", "", "author-whitespace", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckBlocked, domain.WorkflowCheckPass}},
		{"QA duplicate same-head pass first", "", "", "duplicate-pass-first", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"QA duplicate same-head fail first", "", "", "duplicate-failed-first", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"QA duplicate identical", "", "", "duplicate-exact", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"review authority unknown", "", "unverified", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckBlocked, domain.WorkflowCheckPass}},
		{"trusted stale plus outsider current", "", "outsider", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckBlocked, domain.WorkflowCheckPass}},
		{"review forged receipt", "", "forged", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckBlocked, domain.WorkflowCheckPass}},
		{"review changes", "", "changes", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckFail, domain.WorkflowCheckPass}},
		{"review superseded", "", "superseded", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckBlocked, domain.WorkflowCheckPass}},
		{"CI failing", "failed", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckFail, domain.WorkflowCheckPass, domain.WorkflowCheckPass}},
		{"CI partial", "partial", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckPass, domain.WorkflowCheckPass}},
		{"provider protection", "blocked", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckPass, domain.WorkflowCheckPass}},
		{"provider outage", "outage", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"provider wrong identity", "foreign", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"request uppercase alias", "request-uppercase", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"request whitespace alias", "request-whitespace", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"request zero", "request-zero", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"tracked uppercase alias", "tracked-uppercase", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"tracked base uppercase alias", "tracked-base-uppercase", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"tracked zero base", "tracked-base-zero", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"tracked target missing", "tracked-target-missing", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"tracked provider whitespace alias", "tracked-provider-whitespace", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"provider uppercase head", "provider-head-uppercase", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"provider uppercase base", "provider-base-uppercase", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"provider base moved", "provider-base-moved", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"provider target changed same base", "provider-target-changed", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"provider target missing", "provider-target-missing", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"provider foreign base repo", "provider-base-repo", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked, domain.WorkflowCheckBlocked}},
		{"provider CI head uppercase", "ci-head-uppercase", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckPass, domain.WorkflowCheckPass}},
		{"CI absent", "ci-none", "", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckBlocked, domain.WorkflowCheckPass, domain.WorkflowCheckPass}},
		{"review legacy uppercase alias", "", "uppercase", "", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckBlocked, domain.WorkflowCheckPass}},
		{"QA legacy uppercase alias", "", "", "uppercase", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"QA receipt uppercase alias", "", "", "receipt-uppercase", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
		{"QA current pass plus alias duplicate", "", "", "alias-twin", [3]domain.WorkflowCheckState{domain.WorkflowCheckPass, domain.WorkflowCheckPass, domain.WorkflowCheckBlocked}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2027, 1, 2, 1, 0, 0, 0, time.UTC)
			store := sqlitetest.MustOpenAt(t, t.TempDir())
			pr, scm := mergeableActionFixture()
			pr.ProviderID = "fixture-pr"
			pr.BaseSHA = strings.Repeat("b", 40)
			pr.TargetBranch = "main"
			pr.Author = "implementation"
			mode := "auto"
			if tc.qa == "off" {
				mode = "off"
			}
			if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "qa-project", Path: t.TempDir(),
				RegisteredAt: now, Config: domain.ProjectConfig{QAMode: mode}}); err != nil {
				t.Fatal(err)
			}
			workerBirth, qaBirth := now.Add(-2*time.Hour), now.Add(-30*time.Minute)
			if tc.qa == "recreated-worker" {
				workerBirth = now.Add(-10 * time.Minute)
			}
			if tc.qa == "recreated-qa" {
				qaBirth = now.Add(-10 * time.Second)
			}
			worker, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "qa-project", Kind: domain.KindWorker,
				Harness: domain.HarnessClaudeCode, CreatedAt: workerBirth, UpdatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			qa, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "qa-project", Kind: domain.KindWorker,
				Harness: domain.HarnessClaudeCode, ReviewOnly: true, Metadata: domain.SessionMetadata{TaskRole: domain.TaskRoleQA},
				CreatedAt: qaBirth, UpdatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			pr.SessionID = worker.ID
			if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
				t.Fatal(err)
			}
			run := domain.QARun{ID: "qa-run", SessionID: worker.ID, QASessionID: qa.ID, PRURL: pr.URL,
				TargetSHA: pr.HeadSHA, CreatedAt: now.Add(-time.Hour)}
			switch tc.qa {
			case "self":
				run.QASessionID = worker.ID
			case "stale":
				run.TargetSHA = strings.Repeat("c", 40)
			case "uppercase":
				run.TargetSHA = strings.ToUpper(pr.HeadSHA)
			case "foreign":
				run.PRURL = "https://github.com/acme/widgets/pull/41"
			}
			if tc.qa != "absent" {
				if err := store.InsertQARun(ctx, run); err != nil {
					t.Fatal(err)
				}
				if tc.qa != "running" {
					verdict := domain.QAVerdictPassed
					switch tc.qa {
					case "failed":
						verdict = domain.QAVerdictFailed
					case "blocked":
						verdict = domain.QAVerdictBlocked
					}
					scenarios := []domain.QAScenario{{Title: "fixture", Action: "open", Expected: "works",
						Actual: "observed", Evidence: "synthetic evidence", Outcome: verdict}}
					if tc.qa == "malformed" {
						scenarios = nil
					}
					if ok, err := store.CompleteQARun(ctx, run.ID, verdict, scenarios, now.Add(-time.Minute)); err != nil || !ok {
						t.Fatalf("complete QA: %v %v", ok, err)
					}
				}
			}
			scm.observation.Provider, scm.observation.Host, scm.observation.Repo = pr.Provider, pr.Host, pr.Repo
			scm.observation.ObservedAt = now
			scm.observation.PR.ProviderID, scm.observation.PR.BaseSHA, scm.observation.PR.Author = pr.ProviderID, pr.BaseSHA, pr.Author
			scm.observation.PR.TargetBranch = pr.TargetBranch
			scm.observation.Review.Decision = string(domain.ReviewApproved)
			scm.review.Decision = string(domain.ReviewApproved)
			scm.review.Reviews = []ports.SCMReviewSummaryObservation{{ID: "review", Author: "independent",
				State: string(domain.ReviewApproved), TargetSHA: pr.HeadSHA, SubmittedAt: now.Add(-time.Hour)}}
			switch tc.scm {
			case "unstamped":
				scm.observation.ObservedAt = time.Time{}
			case "stale-observation":
				scm.observation.ObservedAt = now.Add(-time.Second)
			case "failed":
				scm.observation.CI.Summary = string(domain.CIFailing)
			case "partial":
				scm.observation.CI.Partial = true
			case "blocked":
				scm.observation.Mergeability.Blockers = []string{"protected"}
			case "outage":
				scm.reviewErr = errors.New("synthetic outage")
			case "foreign":
				scm.observation.PR.ProviderID = "foreign"
			case "provider-head-uppercase":
				scm.observation.PR.HeadSHA = strings.ToUpper(pr.HeadSHA)
			case "provider-base-uppercase":
				scm.observation.PR.BaseSHA = strings.ToUpper(pr.BaseSHA)
			case "provider-base-moved":
				scm.observation.PR.BaseSHA = strings.Repeat("d", 40)
			case "provider-target-changed":
				scm.observation.PR.TargetBranch = "release"
			case "provider-target-missing":
				scm.observation.PR.TargetBranch = ""
			case "provider-base-repo":
				scm.observation.PR.BaseRepo = "other/repo"
			case "ci-head-uppercase":
				scm.observation.CI.HeadSHA = strings.ToUpper(pr.HeadSHA)
			case "ci-none":
				scm.observation.CI.Summary = string(domain.CINone)
			}
			switch tc.review {
			case "none":
				scm.review.Decision = string(domain.ReviewNone)
			case "stale":
				scm.review.Reviews[0].TargetSHA = strings.Repeat("c", 40)
			case "uppercase":
				scm.review.Reviews[0].TargetSHA = strings.ToUpper(pr.HeadSHA)
			case "self":
				scm.review.Reviews[0].Author = pr.Author
			case "author-whitespace":
				scm.observation.PR.Author = " \t "
			case "outsider":
				scm.review.Reviews[0].TargetSHA = strings.Repeat("c", 40)
				scm.review.Reviews = append(scm.review.Reviews, ports.SCMReviewSummaryObservation{ID: "outsider",
					Author: "outsider", State: string(domain.ReviewApproved), TargetSHA: pr.HeadSHA, SubmittedAt: now.Add(-time.Minute)})
			case "changes":
				scm.review.Decision = string(domain.ReviewChangesRequest)
			case "superseded":
				scm.review.Reviews = append(scm.review.Reviews, ports.SCMReviewSummaryObservation{ID: "later",
					Author: "independent", State: string(domain.ReviewChangesRequest), TargetSHA: pr.HeadSHA, SubmittedAt: now.Add(-time.Minute)})
			}
			var verifier QAReportVerifier = syntheticQAReportVerifier(func(_ context.Context, r domain.QARun) (QAReportReceipt, error) {
				if tc.qa == "verifier-error" {
					return QAReportReceipt{}, errors.New("synthetic verification failure")
				}
				receipt := QAReportReceipt{ID: "synthetic-receipt", RunID: r.ID, WorkerID: worker.ID,
					QASessionID: qa.ID, PRURL: r.PRURL, TargetSHA: r.TargetSHA, Verdict: r.Verdict}
				if tc.qa == "forged" {
					receipt.QASessionID = worker.ID
				}
				if tc.qa == "receipt-uppercase" {
					receipt.TargetSHA = strings.ToUpper(receipt.TargetSHA)
				}
				return receipt, nil
			})
			if tc.qa == "unverified" {
				verifier = nil
			}
			var reviewVerifier ReviewApprovalVerifier = syntheticReviewApprovalVerifier(func(_ context.Context, subject domain.WorkflowCheckSubject, approval ports.SCMReviewSummaryObservation) (ReviewApprovalReceipt, error) {
				if approval.Author != "independent" {
					return ReviewApprovalReceipt{}, errors.New("synthetic unknown reviewer authority")
				}
				receipt := ReviewApprovalReceipt{ID: "synthetic-review", ReviewID: approval.ID, Reviewer: approval.Author, Subject: subject}
				if tc.review == "forged" {
					receipt.Subject.HeadSHA = strings.Repeat("c", 40)
				}
				return receipt, nil
			})
			if tc.review == "unverified" {
				reviewVerifier = nil
			}
			verifiers := AutomaticCheckVerifiers{QA: verifier, Review: reviewVerifier}
			writer := &fakeActionWriter{}
			lifecycle := &fakeActionLifecycle{}
			var gateStore actionStore = store
			manualPR := pr
			if tc.qa == "unmapped" {
				persisted, ok, err := store.GetPR(ctx, pr.URL)
				if err != nil || !ok || persisted.SessionID != worker.ID {
					t.Fatalf("fixture must preserve actual SQLite ownership: %v %v %v", persisted.SessionID, ok, err)
				}
				gateStore = automaticRecheckStore{actionStore: store, unmapped: true}
				manualPR.SessionID = ""
			}
			if strings.HasPrefix(tc.qa, "duplicate-") {
				gateStore = automaticRecheckStore{actionStore: store, duplicate: strings.TrimPrefix(tc.qa, "duplicate-")}
			}
			if tc.qa == "alias-twin" {
				alias := run
				alias.ID, alias.TargetSHA = "legacy-alias-run", strings.ToUpper(run.TargetSHA)
				gateStore = automaticRecheckStore{actionStore: store, newer: &alias}
			}
			if strings.HasPrefix(tc.scm, "tracked-") {
				gateStore = automaticRecheckStore{actionStore: store, trackedMutation: func(p *domain.PullRequest) {
					switch tc.scm {
					case "tracked-uppercase":
						p.HeadSHA = strings.ToUpper(p.HeadSHA)
					case "tracked-base-uppercase":
						p.BaseSHA = strings.ToUpper(p.BaseSHA)
					case "tracked-base-zero":
						p.BaseSHA = strings.Repeat("0", 40)
					case "tracked-target-missing":
						p.TargetBranch = ""
					case "tracked-provider-whitespace":
						p.Provider += " "
					}
				}}
			}
			svc := NewActionService(ActionDeps{Store: gateStore, Reader: scm, Merger: scm, MergeWriter: writer,
				Lifecycle: lifecycle, Clock: func() time.Time { return now }})
			// The separate automatic check must not silently change the legacy
			// manual policy, which intentionally permits these three cases.
			if tc.qa == "off" || tc.qa == "unmapped" || tc.qa == "unverified" {
				if err := svc.requirePassedQA(ctx, manualPR, pr.HeadSHA); err != nil {
					t.Fatalf("manual QA behavior changed: %v", err)
				}
			}
			expectedHead := pr.HeadSHA
			switch tc.scm {
			case "request-uppercase":
				expectedHead = strings.ToUpper(expectedHead)
			case "request-whitespace":
				expectedHead = " " + expectedHead
			case "request-zero":
				expectedHead = strings.Repeat("0", 40)
			}
			result := svc.EvaluateAutomaticMergeChecks(ctx, MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: expectedHead}, verifiers)
			if len(result.Checks) != 3 {
				t.Fatalf("checks: %+v", result.Checks)
			}
			for i, check := range result.Checks {
				if check.State != tc.want[i] || check.Reason == "" {
					t.Fatalf("check %d: %+v want %s", i, check, tc.want[i])
				}
			}
			if tc.qa == "unmapped" && result.Checks[2].Reason != "qa_pass_required_worker_unmapped" {
				t.Fatalf("missing adapter association must fail closed: %+v", result.Checks[2])
			}
			if tc.name == "verified" || tc.name == "direct provider timestamp unset" {
				if result.Subject.ProviderPRID != pr.ProviderID || result.Subject.HeadSHA != pr.HeadSHA ||
					result.Subject.BaseSHA != pr.BaseSHA || result.Subject.TargetBranch != pr.TargetBranch || !result.CheckedAt.Equal(now) || len(result.Checks[1].EvidenceIDs) != 2 || len(result.Checks[2].EvidenceIDs) != 2 {
					t.Fatalf("subject and evidence not bound: %+v", result)
				}
				// Recheck on the same head: a cached passing set is not a
				// dispatch permit after QA evidence or project policy changes.
				newer := run
				newer.ID, newer.CreatedAt, newer.Status = "newer", now.Add(-time.Second), domain.ReviewRunRunning
				for _, change := range []automaticRecheckStore{
					{actionStore: store, newer: &newer}, {actionStore: store, off: true},
				} {
					recheck := NewActionService(ActionDeps{Store: change, Reader: scm, Merger: scm,
						MergeWriter: writer, Lifecycle: lifecycle, Clock: func() time.Time { return now }})
					got := recheck.EvaluateAutomaticMergeChecks(ctx, MergeRequest{PRID: "42", PRURL: pr.URL,
						ExpectedHeadSHA: pr.HeadSHA}, verifiers)
					if got.Subject != result.Subject || got.Checks[2].State != domain.WorkflowCheckBlocked {
						t.Fatalf("same-head changed evidence must block: %+v", got)
					}
				}
			}
			// Ordinary evidence is explicitly configured, not an authenticated
			// QAReportReceipt. Every other provider and QA gate stays unchanged.
			policy := &ordinaryStoredQAPolicy{Enabled: true, Grant: automaticMergeOwnerGrant{
				Enabled: true, AllowExpectedHeadOnly: true, OwnerID: "fixture-owner",
				ProjectID: string(worker.ProjectID), WorkerID: worker.ID, WorkerCreatedAt: worker.CreatedAt,
				Revision: "fixture-policy", RepositoryID: "fixture-repo-id", Subject: result.Subject,
			}}
			req := MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: expectedHead}
			ordinary := svc.evaluateOrdinaryAutomaticMergeChecks(ctx, req, reviewVerifier, policy)
			if len(ordinary.Checks) != 3 || ordinary.Checks[0].State != tc.want[0] || ordinary.Checks[1].State != tc.want[1] {
				t.Fatalf("ordinary mode changed provider gates: %+v", ordinary)
			}
			wantQA := tc.want[2]
			if tc.qa == "recreated-worker" || tc.qa == "recreated-qa" {
				wantQA = domain.WorkflowCheckBlocked
			}
			if tc.qa == "unverified" || tc.qa == "forged" || tc.qa == "verifier-error" || tc.qa == "receipt-uppercase" {
				wantQA = domain.WorkflowCheckPass
			}
			if ordinary.Checks[2].State != wantQA {
				t.Fatalf("ordinary QA: %+v want %s", ordinary.Checks[2], wantQA)
			}
			if wantQA == domain.WorkflowCheckPass {
				check := ordinary.Checks[2]
				if check.Reason != "qa_pass_recorded_operational" || len(check.EvidenceIDs) != 2 || !strings.HasPrefix(check.EvidenceIDs[1], "recorded-qa:") {
					t.Fatalf("ordinary report mislabeled: %+v", check)
				}
				// No silent fallback when policy is omitted, disabled or foreign.
				for _, mutate := range []func(*ordinaryStoredQAPolicy){
					func(p *ordinaryStoredQAPolicy) { p.Enabled = false },
					func(p *ordinaryStoredQAPolicy) { p.Grant.ProjectID = "elsewhere" },
					func(p *ordinaryStoredQAPolicy) { p.Grant.Subject.TargetBranch = "release" },
					func(p *ordinaryStoredQAPolicy) { p.Grant.WorkerCreatedAt = worker.CreatedAt.Add(-time.Hour) },
				} {
					bad := *policy
					mutate(&bad)
					if got := svc.evaluateOrdinaryAutomaticMergeChecks(ctx, req, reviewVerifier, &bad); got.Checks[2].State != domain.WorkflowCheckBlocked {
						t.Fatalf("foreign/disabled policy passed: %+v", got)
					}
				}
				if got := svc.evaluateOrdinaryAutomaticMergeChecks(ctx, req, reviewVerifier, nil); got.Checks[2].State != domain.WorkflowCheckBlocked {
					t.Fatalf("missing ordinary policy passed: %+v", got)
				}
			}
			if scm.mergeCalls != 0 || writer.writeCalls != 0 || lifecycle.calls != 0 {
				t.Fatalf("read-only check performed mutation: merge=%d write=%d lifecycle=%d", scm.mergeCalls, writer.writeCalls, lifecycle.calls)
			}
		})
	}
}
