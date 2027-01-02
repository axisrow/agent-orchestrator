package pr

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	intentstore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// Test-only adapter to the exact existing v4 durable store. It is not a new
// journal or a production authority binding.
type automaticSQLiteJournal struct{ store *sqlite.Store }

func automaticSQLiteScope(scope mergePassScope) intentstore.PRMergeIntentScope {
	return intentstore.PRMergeIntentScope{Provider: scope.Provider, Host: scope.Host, RepositoryID: scope.RepositoryID, TargetBranch: scope.TargetBranch}
}

func (j automaticSQLiteJournal) Pending(ctx context.Context, scope mergePassScope) (mergePassIntentRef, bool, error) {
	i, found, err := j.store.PendingPRMergeIntent(ctx, automaticSQLiteScope(scope))
	if err != nil || !found {
		return mergePassIntentRef{}, false, err
	}
	return mergePassIntentRef{ID: i.ID, ProviderPRID: i.PRProviderID, Revision: mergePassRevision{
		Scope:  mergePassScope{Provider: i.Scope.Provider, Host: i.Scope.Host, RepositoryID: i.Scope.RepositoryID, TargetBranch: i.Scope.TargetBranch},
		Number: i.Number, Head: i.Head, Base: i.Base}}, true, nil
}

func (j automaticSQLiteJournal) Reserve(ctx context.Context, r mergePassReservation) (bool, error) {
	i := r.Intent
	return j.store.ReservePRMergeIntent(ctx, intentstore.PRMergeIntent{ID: i.ID, Scope: automaticSQLiteScope(i.Revision.Scope),
		PRProviderID: i.ProviderPRID, Number: i.Revision.Number, Head: i.Revision.Head, Base: i.Revision.Base,
		EvidenceDigest: r.EvidenceDigest, ObservedAt: r.ObservedAt, ReservedAt: r.ReservedAt})
}

// A head-only fake SCM deliberately does not implement any synthetic provider
// base fence. It exercises ordinary ActionService.Merge with an expected-head
// request, changes only its in-memory fixture, and can hide the terminal fact
// until after a simulated restart. No network or provider account.
type automaticOrdinarySCM struct {
	*fakeSCMAction
	now          *time.Time
	hideTerminal bool
	fetchCalls   int
	beforeFetch  func(int)
}

func (f *automaticOrdinarySCM) FetchPullRequests(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	f.fetchCalls++
	if f.beforeFetch != nil {
		f.beforeFetch(f.fetchCalls)
	}
	if f.observation.PR.Merged && f.hideTerminal {
		return nil, errors.New("synthetic readback outage")
	}
	return f.fakeSCMAction.FetchPullRequests(ctx, refs)
}

func (f *automaticOrdinarySCM) MergePullRequest(_ context.Context, request ports.SCMMergeRequest) (ports.SCMMergeResult, error) {
	f.mergeCalls++
	f.request = request
	if request.ExpectedHeadSHA != f.observation.PR.HeadSHA || request.Method != ports.SCMMergeSquash {
		return ports.SCMMergeResult{}, ports.ErrSCMHeadChanged
	}
	*f.now = f.now.Add(time.Second)
	f.observation.PR.Merged = true
	f.observation.PR.State = "merged"
	f.observation.PR.ProviderState = "MERGED"
	f.observation.PR.MergedAtProvider = *f.now
	f.observation.PR.MergeCommitSHA = strings.Repeat("c", 40)
	f.observation.ObservedAt = *f.now
	if f.hideTerminal {
		return ports.SCMMergeResult{}, errors.New("synthetic lost merge response")
	}
	return ports.SCMMergeResult{MergeCommitSHA: f.observation.PR.MergeCommitSHA}, nil
}

// Full repository fixture: existing typed #911 check evaluator, actual
// ActionService.Merge, exact v4 SQLite reserve/reconcile methods and a fake
// provider. The owner/base-bound receipt verifier and preview are deliberately
// synthetic, not a production permission or proof of a real base CAS.
func TestAutomaticMergeOrdinarySQLiteRestartAndAmbiguousEffect(t *testing.T) {
	for _, name := range []string{"confirmed", "lost response and restart", "same head retarget at manual refresh", "same head base changed at manual refresh", "review withdrawn at manual refresh", "QA policy disabled at manual refresh", "new receipt at final check", "same worker ID replacement at final check", "grant revision changed at final check", "already merged conflicting target at manual refresh"} {
		hide := name == "lost response and restart"
		refuse := name != "confirmed" && !hide
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			db, err := sqlitetest.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if db != nil {
					if err := db.Close(); err != nil {
						t.Error(err)
					}
				}
			}()
			now := time.Now().UTC().Truncate(time.Second)
			clock := func() time.Time { return now }
			if err := db.UpsertProject(ctx, domain.ProjectRecord{ID: "qa-project", Path: t.TempDir(), RegisteredAt: now,
				Config: domain.ProjectConfig{QAMode: "auto"}}); err != nil {
				t.Fatal(err)
			}
			worker, err := db.CreateSession(ctx, domain.SessionRecord{ProjectID: "qa-project", Kind: domain.KindWorker,
				Harness: domain.HarnessClaudeCode, CreatedAt: now, UpdatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			qa, err := db.CreateSession(ctx, domain.SessionRecord{ProjectID: "qa-project", Kind: domain.KindWorker,
				Harness: domain.HarnessClaudeCode, ReviewOnly: true, Metadata: domain.SessionMetadata{TaskRole: domain.TaskRoleQA},
				CreatedAt: now, UpdatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			pr, scm := mergeableActionFixture()
			pr.SessionID, pr.ProviderID, pr.BaseSHA, pr.TargetBranch, pr.Author = worker.ID, "fixture-pr", strings.Repeat("b", 40), "main", "implementation"
			pr.ObservedAt, pr.LastSeenAt, pr.ProviderState = now, now, "OPEN"
			if err := db.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
				t.Fatal(err)
			}
			run := domain.QARun{ID: "qa-run", SessionID: worker.ID, QASessionID: qa.ID, PRURL: pr.URL,
				TargetSHA: pr.HeadSHA, CreatedAt: now.Add(-time.Hour)}
			if err := db.InsertQARun(ctx, run); err != nil {
				t.Fatal(err)
			}
			scenarios := []domain.QAScenario{{Title: "fixture", Action: "test", Expected: "works", Actual: "observed",
				Evidence: "synthetic exact integration result", Outcome: domain.QAVerdictPassed}}
			if ok, err := db.CompleteQARun(ctx, run.ID, domain.QAVerdictPassed, scenarios, now.Add(-time.Minute)); err != nil || !ok {
				t.Fatalf("complete QA: %v %v", ok, err)
			}
			scm.observation.Provider, scm.observation.Host, scm.observation.Repo = pr.Provider, pr.Host, pr.Repo
			scm.observation.ObservedAt = now
			scm.observation.PR.ProviderID, scm.observation.PR.BaseSHA, scm.observation.PR.Author = pr.ProviderID, pr.BaseSHA, pr.Author
			scm.observation.PR.TargetBranch, scm.observation.PR.State, scm.observation.PR.ProviderState = pr.TargetBranch, "open", "OPEN"
			scm.observation.Review.Decision, scm.review.Decision = string(domain.ReviewApproved), string(domain.ReviewApproved)
			scm.review.Reviews = []ports.SCMReviewSummaryObservation{{ID: "review", Author: "independent",
				State: string(domain.ReviewApproved), TargetSHA: pr.HeadSHA, SubmittedAt: now.Add(-time.Hour)}}
			provider := &automaticOrdinarySCM{fakeSCMAction: scm, now: &now, hideTerminal: hide}
			// First two fetches are the initial and post-reservation strict
			// checks. The third is the actual later ordinary action refresh.
			provider.beforeFetch = func(n int) {
				if n != 3 {
					return
				}
				switch name {
				case "already merged conflicting target at manual refresh":
					provider.observation.PR.Merged = true
					provider.observation.PR.State = "merged"
					provider.observation.PR.ProviderState = "MERGED"
					provider.observation.PR.TargetBranch = "release"
					provider.observation.PR.MergeCommitSHA = strings.Repeat("c", 40)
				case "same head retarget at manual refresh":
					provider.observation.PR.TargetBranch = "release"
				case "same head base changed at manual refresh":
					provider.observation.PR.BaseSHA = strings.Repeat("f", 40)
				case "review withdrawn at manual refresh":
					provider.observation.Review.Decision = ""
					provider.review.Decision = ""
				case "QA policy disabled at manual refresh":
					project, ok, err := db.GetProject(ctx, "qa-project")
					if err != nil || !ok {
						t.Fatalf("read fixture policy: %v %v", ok, err)
					}
					project.Config.QAMode = "off"
					if err := db.UpsertProject(ctx, project); err != nil {
						t.Fatal(err)
					}
				}
			}
			qaChecks := 0
			verifiers := AutomaticCheckVerifiers{
				QA: syntheticQAReportVerifier(func(_ context.Context, r domain.QARun) (QAReportReceipt, error) {
					qaChecks++
					receiptID := "synthetic-qa-receipt"
					if name == "new receipt at final check" && qaChecks >= 3 {
						receiptID = "synthetic-new-qa-receipt"
					}
					return QAReportReceipt{ID: receiptID, RunID: r.ID, WorkerID: worker.ID, QASessionID: qa.ID,
						PRURL: r.PRURL, TargetSHA: r.TargetSHA, Verdict: r.Verdict}, nil
				}),
				Review: syntheticReviewApprovalVerifier(func(_ context.Context, subject domain.WorkflowCheckSubject, review ports.SCMReviewSummaryObservation) (ReviewApprovalReceipt, error) {
					return ReviewApprovalReceipt{ID: "synthetic-review-receipt", ReviewID: review.ID, Reviewer: review.Author, Subject: subject}, nil
				}),
			}
			scope := mergePassScope{Provider: pr.Provider, Host: pr.Host, RepositoryID: "fixture-immutable-repo", TargetBranch: pr.TargetBranch}
			revision := mergePassRevision{Scope: scope, Number: pr.Number, Head: pr.HeadSHA, Base: pr.BaseSHA}
			subject := domain.WorkflowCheckSubject{Provider: pr.Provider, Host: pr.Host, Repository: pr.Repo, ProviderPRID: pr.ProviderID,
				PRURL: pr.URL, Number: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, TargetBranch: pr.TargetBranch}
			sourceReads := 0
			source := func(_ context.Context, _ mergePassScope, started time.Time) (automaticMergeSnapshot, error) {
				sourceReads++
				birth, grantRevision := worker.CreatedAt, "policy-1"
				if sourceReads >= 3 {
					if name == "same worker ID replacement at final check" {
						birth = birth.Add(-time.Hour)
					}
					if name == "grant revision changed at final check" {
						grantRevision = "policy-2"
					}
				}
				// Explicit synthetic trusted opt-in + exact base-bound task/CI/
				// review/QA proof. Actual #911 performs its independent checks.
				proof := &mergePassProof{Revision: revision, VerifiedAt: now}
				candidate := mergePassCandidate{Revision: revision, Open: true, Mergeable: true, Policy: proof, Task: proof,
					CI: proof, Review: proof, QA: proof, HumanRequirement: mergePassHumanNotRequired}
				return automaticMergeSnapshot{
					Input: mergePassInput{Scope: scope, Base: pr.BaseSHA, StartedAt: started, ObservedAt: now,
						Authoritative: true, BaseFenced: false, Candidates: []mergePassCandidate{candidate}},
					Evidence: map[mergePassRevision]mergePassEvidence{revision: {ProviderPRID: pr.ProviderID, Digest: strings.Repeat("d", 64)}},
					Bindings: map[mergePassRevision]automaticMergeBinding{revision: {Subject: subject, PreviewTree: strings.Repeat("e", 40), PreviewVerifiedAt: now,
						Grant: &automaticMergeOwnerGrant{Enabled: true, AllowExpectedHeadOnly: true, OwnerID: "fixture-owner",
							ProjectID: "qa-project", WorkerID: worker.ID, WorkerCreatedAt: birth, Revision: grantRevision, RepositoryID: scope.RepositoryID, Subject: subject, VerifiedAt: now}}},
				}, nil
			}
			lifecycle := &fakeActionLifecycle{}
			firstReconcile := true
			reconcile := func(ctx context.Context, intent mergePassIntentRef) (bool, error) {
				if firstReconcile {
					firstReconcile = false
					stored, found, readErr := db.GetPR(ctx, pr.URL)
					if readErr != nil || !found || stored.Merged || lifecycle.calls != 0 {
						t.Fatalf("eager projection before journal reconciliation: %+v %v %v lifecycle=%d", stored, found, readErr, lifecycle.calls)
					}
				}
				// Actual product wiring needs a trusted existing observer/reader
				// adapter here. The test persists only this synthetic full
				// terminal observation before invoking the exact v4 method.
				rows, err := provider.FetchPullRequests(ctx, []ports.SCMPRRef{{Repo: ports.SCMRepo{Provider: pr.Provider, Host: pr.Host, Repo: pr.Repo}, URL: pr.URL, Number: pr.Number}})
				if err != nil {
					return false, err
				}
				if len(rows) != 1 || !rows[0].Fetched || !rows[0].PR.Merged {
					return false, nil
				}
				o := rows[0]
				if o.PR.TargetBranch != intent.Revision.Scope.TargetBranch || o.PR.ProviderID != intent.ProviderPRID || o.PR.Number != intent.Revision.Number || o.PR.HeadSHA != intent.Revision.Head || o.PR.BaseSHA != intent.Revision.Base {
					return false, nil
				}
				now = now.Add(time.Second)
				p := pr
				p.HeadSHA, p.BaseSHA, p.ProviderState = o.PR.HeadSHA, o.PR.BaseSHA, o.PR.ProviderState
				p.Merged, p.Closed, p.MergeCommitSHA, p.MergedAtProvider = true, false, o.PR.MergeCommitSHA, o.PR.MergedAtProvider
				p.ObservedAt, p.LastSeenAt = now, now
				if err := db.WriteSCMObservation(ctx, p, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
					return false, err
				}
				return db.ReconcilePRMergeIntent(ctx, intentstore.PRMergeReadback{IntentID: intent.ID, Scope: automaticSQLiteScope(intent.Revision.Scope),
					PRProviderID: o.PR.ProviderID, Number: o.PR.Number, Head: o.PR.HeadSHA, Base: o.PR.BaseSHA, ProviderState: o.PR.ProviderState,
					MergeCommit: o.PR.MergeCommitSHA, ObservedAt: now, TerminalAt: o.PR.MergedAtProvider, Authoritative: true, Merged: true}, now)
			}
			runPass := func(id string) (automaticMergePassResult, error) {
				svc := NewActionService(ActionDeps{Store: db, Reader: provider, Merger: provider, MergeWriter: db, Lifecycle: lifecycle, Clock: clock, RetryBackoff: time.Millisecond})
				return svc.automaticMergePass(ctx, scope, id, automaticMergeController{mode: automaticMergeExpectedHeadOnly,
					journal: automaticSQLiteJournal{store: db}, observe: source, reconcile: reconcile, clock: clock}, verifiers)
			}
			result, err := runPass("intent-1")
			if refuse {
				if err == nil || result.Attempted || result.Settled || provider.mergeCalls != 0 {
					t.Fatalf("stale later evidence dispatched: %+v %v calls=%d", result, err, provider.mergeCalls)
				}
				pending, found, readErr := db.PendingPRMergeIntent(ctx, automaticSQLiteScope(scope))
				if readErr != nil || !found || pending.ID != "intent-1" {
					t.Fatalf("pre-effect refusal did not retain pending intent: %+v %v %v", pending, found, readErr)
				}
				if name == "already merged conflicting target at manual refresh" {
					stored, found, readErr := db.GetPR(ctx, pr.URL)
					if readErr != nil || !found || stored.Merged || stored.TargetBranch != pr.TargetBranch {
						t.Fatalf("automatic early merged path projected unverified state: %+v %v %v", stored, found, readErr)
					}
				}
				again, err := runPass("duplicate-event")
				if err != nil || again.Attempted || again.Settled || provider.mergeCalls != 0 {
					t.Fatalf("pending refusal replayed provider effect: %+v %v", again, err)
				}
				return
			}
			if !result.Attempted || provider.mergeCalls != 1 || provider.request.ExpectedHeadSHA != pr.HeadSHA {
				t.Fatalf("ordinary action wasn't called exactly once: %+v %v calls=%d", result, err, provider.mergeCalls)
			}
			if hide {
				if err == nil || result.Settled {
					t.Fatalf("lost response incorrectly settled: %+v %v", result, err)
				}
				pending, found, err := db.PendingPRMergeIntent(ctx, automaticSQLiteScope(scope))
				if err != nil || !found || pending.ID != "intent-1" {
					t.Fatalf("durable pending missing: %+v %v %v", pending, found, err)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db = nil
				db, err = sqlite.Open(dir)
				if err != nil {
					t.Fatal(err)
				}
				got, err := runPass("still-unknown")
				if err == nil || got.Attempted || got.Settled || provider.mergeCalls != 1 {
					t.Fatalf("restart repeated provider effect: %+v %v", got, err)
				}
				provider.hideTerminal = false
				got, err = runPass("terminal-readback")
				if err != nil || got.Attempted || !got.Settled || provider.mergeCalls != 1 {
					t.Fatalf("exact terminal readback: %+v %v", got, err)
				}
			} else if err != nil || !result.Settled {
				t.Fatalf("confirmed merge not durably settled: %+v %v", result, err)
			}
			if _, found, err := db.PendingPRMergeIntent(ctx, automaticSQLiteScope(scope)); err != nil || found {
				t.Fatalf("settled slot still pending: %v %v", found, err)
			}
			// A repeated event after settlement cannot use the old still
			// serialized candidate/preview; typed checks see the terminal PR.
			again, err := runPass("duplicate-event")
			if err != nil || again.Attempted || provider.mergeCalls != 1 {
				t.Fatalf("replayed terminal effect: %+v %v", again, err)
			}
		})
	}
}

func TestAutomaticMergeActionDefersAllTerminalProjection(t *testing.T) {
	for _, name := range []string{"success", "ambiguous same head", "ambiguous different head"} {
		t.Run(name, func(t *testing.T) {
			pr, scm := mergeableActionFixture()
			pr.SessionID = "session-1"
			writer, lifecycle := &fakeActionWriter{}, &fakeActionLifecycle{}
			providerErr := errors.New("synthetic lost response")
			if name != "success" {
				scm.mergeErr = providerErr
				terminal := scm.observation
				terminal.PR.Merged = true
				terminal.PR.MergeCommitSHA = strings.Repeat("c", 40)
				if name == "ambiguous different head" {
					terminal.PR.HeadSHA = strings.Repeat("f", 40)
				}
				scm.fetchObs = []ports.SCMObservation{scm.observation, terminal}
			}
			svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm,
				MergeWriter: writer, Lifecycle: lifecycle, RetryBackoff: time.Millisecond})
			calls := 0
			result, err := svc.mergeWithFinalCheck(t.Context(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA},
				func(context.Context, domain.PullRequest, ports.SCMObservation, ports.SCMReviewObservation) error {
					calls++
					return nil
				})
			if name == "success" {
				if err != nil || result.MergeCommitSHA != "merge-sha" || !result.StateChangedAt.IsZero() || result.State != "" || len(result.Retargetable) != 0 {
					t.Fatalf("raw receipt: %+v %v", result, err)
				}
			} else if !errors.Is(err, providerErr) {
				t.Fatalf("ambiguous response lost: %+v %v", result, err)
			}
			if calls != 1 || scm.mergeCalls != 1 || scm.fetchCalls != 1 || writer.writeCalls != 0 || lifecycle.calls != 0 {
				t.Fatalf("eager automatic side effect: check=%d merge=%d fetch=%d persist=%d lifecycle=%d", calls, scm.mergeCalls, scm.fetchCalls, writer.writeCalls, lifecycle.calls)
			}
		})
	}
}
