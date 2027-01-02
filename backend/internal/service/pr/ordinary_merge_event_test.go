package pr

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	intentstore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// Isolated real SQLite + actual QA Submit event + ordinary controller with
// fake SCM. No provider account, network or production policy is used.
func TestOrdinaryAutoMergeOnCommittedQAEvent(t *testing.T) {
	for _, cycles := range []int{0, 1, 5, 50} {
		t.Run(fmt.Sprint(cycles), func(t *testing.T) {
			ctx := t.Context()
			db := sqlitetest.MustOpenAt(t, t.TempDir())
			now := time.Now().UTC().Truncate(time.Second).Add(time.Minute)
			clock := func() time.Time { return now }
			const projectID = "synthetic-project"
			if err := db.UpsertProject(ctx, domain.ProjectRecord{ID: projectID, Path: t.TempDir(), RegisteredAt: now.Add(-3 * time.Hour),
				Config: domain.ProjectConfig{QAMode: "auto"}}); err != nil {
				t.Fatal(err)
			}
			worker, err := db.CreateSession(ctx, domain.SessionRecord{ProjectID: projectID, Kind: domain.KindWorker,
				Harness: domain.HarnessClaudeCode, CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			pr, scm := mergeableActionFixture()
			pr.SessionID, pr.ProviderID, pr.BaseSHA, pr.TargetBranch, pr.Author = worker.ID, "fixture-pr", strings.Repeat("b", 40), "main", "implementation"
			pr.ObservedAt, pr.LastSeenAt, pr.ProviderState = now, now, "OPEN"
			reviewer := domain.Review{ID: "fixture-reviewer", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerClaudeCode,
				PRURL: pr.URL, ReviewerLaunchID: "fixture-review-launch", InterfaceMode: domain.ReviewerInterfaceTUI, CreatedAt: now.Add(-90 * time.Minute), UpdatedAt: now}
			if err := db.UpsertReview(ctx, reviewer); err != nil {
				t.Fatal(err)
			}
			provider := &automaticOrdinarySCM{fakeSCMAction: scm, now: &now}
			lifecycle := &fakeActionLifecycle{}
			svc := NewActionService(ActionDeps{Store: db, Reader: provider, Merger: provider, MergeWriter: db, Lifecycle: lifecycle, Clock: clock, RetryBackoff: time.Millisecond})
			scope := mergePassScope{Provider: pr.Provider, Host: pr.Host, RepositoryID: "fixture-repo-id", TargetBranch: pr.TargetBranch}
			var policy ordinaryStoredQAPolicy
			var revision mergePassRevision
			var subject domain.WorkflowCheckSubject
			// A genuine provider adapter supplies preview in production. Here
			// only the fake provider fixture supplies deterministic exact data.
			source := func(ctx context.Context, _ mergePassScope, started time.Time) (automaticMergeSnapshot, error) {
				checks := svc.evaluateOrdinaryAutomaticMergeChecks(ctx, MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA}, nil, &policy)
				proof := &mergePassProof{Revision: revision, VerifiedAt: now}
				candidate := mergePassCandidate{Revision: revision, Open: true, Mergeable: true, Policy: proof, Task: proof, HumanRequirement: mergePassHumanNotRequired}
				for _, check := range checks.Checks {
					if check.State != domain.WorkflowCheckPass {
						continue
					}
					switch check.Kind {
					case checkSCM:
						candidate.CI = proof
					case checkReview:
						candidate.Review = proof
					case checkQA:
						candidate.QA = proof
					}
				}
				grant := policy.Grant
				grant.VerifiedAt = now
				return automaticMergeSnapshot{Input: mergePassInput{Scope: scope, Base: pr.BaseSHA, StartedAt: started, ObservedAt: now, Authoritative: true,
					Candidates: []mergePassCandidate{candidate}}, Evidence: map[mergePassRevision]mergePassEvidence{revision: {ProviderPRID: pr.ProviderID, Digest: strings.Repeat("d", 64)}},
					Bindings: map[mergePassRevision]automaticMergeBinding{revision: {Subject: subject, PreviewTree: strings.Repeat("e", 40), PreviewVerifiedAt: now, Grant: &grant}}}, nil
			}
			reconcile := func(ctx context.Context, intent mergePassIntentRef) (bool, error) {
				rows, err := provider.FetchPullRequests(ctx, []ports.SCMPRRef{{Repo: ports.SCMRepo{Provider: pr.Provider, Host: pr.Host, Repo: pr.Repo}, URL: pr.URL, Number: pr.Number}})
				if err != nil || len(rows) != 1 {
					return false, err
				}
				o := rows[0]
				if !o.Fetched || !o.PR.Merged || o.PR.ProviderID != intent.ProviderPRID || o.PR.HeadSHA != intent.Revision.Head || o.PR.BaseSHA != intent.Revision.Base || o.PR.TargetBranch != intent.Revision.Scope.TargetBranch {
					return false, nil
				}
				stored, found, err := db.GetPR(ctx, pr.URL)
				if err != nil || !found {
					return false, err
				}
				if stored.Merged || lifecycle.calls != 0 {
					return false, fmt.Errorf("automatic eager local projection")
				}
				now = now.Add(time.Second)
				p := pr
				p.Merged = true
				p.ProviderState = "MERGED"
				p.MergeCommitSHA = o.PR.MergeCommitSHA
				p.MergedAtProvider = o.PR.MergedAtProvider
				p.ObservedAt = now
				p.LastSeenAt = now
				if err := db.WriteSCMObservation(ctx, p, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
					return false, err
				}
				return db.ReconcilePRMergeIntent(ctx, intentstore.PRMergeReadback{IntentID: intent.ID, Scope: automaticSQLiteScope(scope), PRProviderID: o.PR.ProviderID,
					Number: pr.Number, Head: o.PR.HeadSHA, Base: o.PR.BaseSHA, ProviderState: "MERGED", MergeCommit: o.PR.MergeCommitSHA, ObservedAt: now, TerminalAt: o.PR.MergedAtProvider, Authoritative: true, Merged: true}, now)
			}
			type result struct {
				value automaticMergePassResult
				err   error
			}
			events := make(chan qasvc.CommittedResultHint, 1)
			results := make(chan result, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				for hint := range events {
					if hint.WorkerID != worker.ID || hint.PRURL != subject.PRURL || hint.TargetSHA != subject.HeadSHA {
						results <- result{}
						continue
					}
					got, err := svc.automaticMergePass(ctx, scope, "fixture-intent-"+hint.TargetSHA, automaticMergeController{mode: automaticMergeExpectedHeadOnly,
						recordedQA: &policy, journal: automaticSQLiteJournal{store: db}, observe: source, reconcile: reconcile, clock: clock}, AutomaticCheckVerifiers{})
					results <- result{got, err}
				}
			}()
			defer func() { close(events); <-done }()
			consume := func() result {
				t.Helper()
				select {
				case r := <-results:
					return r
				case <-time.After(5 * time.Second):
					t.Fatal("event was not consumed")
					return result{}
				}
			}
			qaService := qasvc.New(db, qasvc.WithClock(clock, func() string { return "unused" }), qasvc.WithCommittedResultWake(func(h qasvc.CommittedResultHint) {
				select {
				case events <- h:
				default:
					t.Error("test event queue full")
				}
			}))
			var oldHint qasvc.CommittedResultHint
			for i := 0; i <= cycles; i++ {
				pr.HeadSHA = fmt.Sprintf("%040x", i+1)
				pr.ObservedAt, pr.LastSeenAt = now, now
				pr.CI = domain.CIPassing
				pr.Review = domain.ReviewNone
				pr.Merged = false
				pr.ProviderState = "OPEN"
				if err := db.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
					t.Fatal(err)
				}
				if err := db.TouchPRSeen(ctx, pr.URL, now); err != nil {
					t.Fatal(err)
				}
				// Reset fake provider to this immutable revision, not a stale old approval.
				scm.observation.Provider, scm.observation.Host, scm.observation.Repo = pr.Provider, pr.Host, pr.Repo
				scm.observation.ObservedAt = now
				scm.observation.PR.ProviderID, scm.observation.PR.BaseSHA, scm.observation.PR.Author = pr.ProviderID, pr.BaseSHA, pr.Author
				scm.observation.PR.HeadSHA, scm.observation.PR.TargetBranch, scm.observation.PR.State = pr.HeadSHA, pr.TargetBranch, "open"
				scm.observation.PR.Merged = false
				scm.observation.CI.HeadSHA, scm.observation.CI.Summary = pr.HeadSHA, string(domain.CIPassing)
				scm.observation.Review.Decision, scm.review.Decision = string(domain.ReviewNone), string(domain.ReviewNone)
				revision = mergePassRevision{Scope: scope, Number: pr.Number, Head: pr.HeadSHA, Base: pr.BaseSHA}
				subject = domain.WorkflowCheckSubject{Provider: pr.Provider, Host: pr.Host, Repository: pr.Repo, ProviderPRID: pr.ProviderID, PRURL: pr.URL, Number: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, TargetBranch: pr.TargetBranch}
				policy = ordinaryStoredQAPolicy{Enabled: true, InternalReview: true, Grant: automaticMergeOwnerGrant{Enabled: true, AllowExpectedHeadOnly: true, OwnerID: "fixture-owner",
					ProjectID: projectID, WorkerID: worker.ID, WorkerCreatedAt: worker.CreatedAt, Revision: fmt.Sprintf("fixture-policy-%d", i), RepositoryID: scope.RepositoryID, Subject: subject, VerifiedAt: now}}
				created := now.Add(-time.Hour + time.Duration(i)*time.Second)
				run := domain.ReviewRun{ID: fmt.Sprintf("review-%d", i), ReviewID: reviewer.ID, SessionID: worker.ID, Harness: reviewer.Harness,
					PRURL: pr.URL, TargetSHA: pr.HeadSHA, Status: domain.ReviewRunRunning, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: created}
				if err := db.InsertReviewRun(ctx, run); err != nil {
					t.Fatal(err)
				}
				if ok, err := db.StartReviewRun(ctx, run.ID, reviewer.ID, worker.ID, reviewer.ReviewerLaunchID); err != nil || !ok {
					t.Fatalf("start review: %v %v", ok, err)
				}
				verdict := domain.VerdictChangesRequested
				if i == cycles {
					verdict = domain.VerdictApproved
				}
				if ok, err := db.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunComplete, verdict, "synthetic review evidence", "[]", "", false); err != nil || !ok {
					t.Fatalf("record review: %v %v", ok, err)
				}
				qa, err := db.CreateSession(ctx, domain.SessionRecord{ProjectID: projectID, Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, ReviewOnly: true,
					Metadata: domain.SessionMetadata{TaskRole: domain.TaskRoleQA}, CreatedAt: created.Add(time.Second), UpdatedAt: now})
				if err != nil {
					t.Fatal(err)
				}
				qaRun := domain.QARun{ID: fmt.Sprintf("qa-%d", i), SessionID: worker.ID, QASessionID: qa.ID, PRURL: pr.URL, TargetSHA: pr.HeadSHA, Status: domain.ReviewRunRunning, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: created}
				if err := db.InsertQARun(ctx, qaRun); err != nil {
					t.Fatal(err)
				}
				hint := qasvc.CommittedResultHint{WorkerID: worker.ID, RunID: qaRun.ID, PRURL: pr.URL, TargetSHA: pr.HeadSHA}
				if i > 0 {
					events <- oldHint
					if got := consume(); got.err != nil || got.value.Attempted {
						t.Fatalf("late old head event dispatched: %+v", got)
					}
				}
				// A current event with no QA PASS cannot issue a reservation/write.
				events <- hint
				if got := consume(); got.err != nil || got.value.Attempted {
					t.Fatalf("missing QA dispatched: %+v", got)
				}
				scenarios := []domain.QAScenario{{Title: "fixture", Action: "test", Expected: "works", Actual: "observed", Evidence: "synthetic scenario result", Outcome: domain.QAVerdictPassed}}
				if _, err := qaService.Submit(ctx, worker.ID, qaRun.ID, pr.URL, pr.HeadSHA, scenarios); err != nil {
					t.Fatal(err)
				}
				got := consume() // only the committed QA event invokes the pass
				if i < cycles {
					if got.err != nil || got.value.Attempted || provider.mergeCalls != 0 {
						t.Fatalf("revision %d with changes requested merged: %+v calls=%d", i, got, provider.mergeCalls)
					}
				} else if got.err != nil || !got.value.Attempted || !got.value.Settled || provider.mergeCalls != 1 || provider.request.ExpectedHeadSHA != pr.HeadSHA {
					t.Fatalf("final event did not merge once: %+v calls=%d", got, provider.mergeCalls)
				}
				oldHint = hint
			}
			events <- oldHint
			if got := consume(); got.err != nil || got.value.Attempted || provider.mergeCalls != 1 {
				t.Fatalf("duplicate terminal event wrote: %+v calls=%d", got, provider.mergeCalls)
			}
			if _, found, err := db.PendingPRMergeIntent(ctx, automaticSQLiteScope(scope)); err != nil || found {
				t.Fatalf("terminal intent not settled: %v %v", found, err)
			}
		})
	}
}
