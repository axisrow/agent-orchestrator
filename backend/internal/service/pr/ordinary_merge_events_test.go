package pr

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// This provider is in-memory only. Actual SQLite rows, actual QA Submit,
// exact committed CDC events and the actual ordinary action/journal run below.
type ordinaryEventProvider struct {
	*automaticOrdinarySCM
	login           string
	accountID       int64
	previewAuthor   string
	previewAuthorID int64
	previewCalls    int
	beforePreview   func(int)
	repositoryID    int64
	previewMismatch bool
	reject          bool
}

func (f *ordinaryEventProvider) ReadAuthenticatedMergeOwner(context.Context) (ports.SCMMergeOwnerIdentity, error) {
	return ports.SCMMergeOwnerIdentity{Login: f.login, ID: f.accountID, Human: true}, nil
}
func (f *ordinaryEventProvider) ResolveGitHubRepository(_ context.Context, owner, name string) (ports.GitHubRepository, error) {
	return ports.GitHubRepository{ID: f.repositoryID, FullName: owner + "/" + name}, nil
}
func (f *ordinaryEventProvider) ReadMergePreview(_ context.Context, r ports.SCMMergePreviewRequest) (ports.SCMMergePreview, error) {
	f.previewCalls++
	if f.beforePreview != nil {
		f.beforePreview(f.previewCalls)
	}
	if r.ExpectedAuthorLogin != f.previewAuthor || r.ExpectedAuthorID != f.previewAuthorID {
		return ports.SCMMergePreview{}, nil
	}
	if f.previewMismatch {
		r.RepositoryID++
	}
	return ports.SCMMergePreview{Request: r, PreviewCommit: strings.Repeat("d", 40), PreviewTree: strings.Repeat("e", 40), ObservedAt: time.Now().UTC()}, nil
}
func (f *ordinaryEventProvider) FetchPullRequests(ctx context.Context, r []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	// Like the direct network adapter, the synchronous read does not invent an
	// observation timestamp. This is not a stale provider response fixture.
	f.observation.ObservedAt = time.Time{}
	return f.automaticOrdinarySCM.FetchPullRequests(ctx, r)
}
func (f *ordinaryEventProvider) MergePullRequest(ctx context.Context, r ports.SCMMergeRequest) (ports.SCMMergeResult, error) {
	if f.reject {
		f.mergeCalls++
		return ports.SCMMergeResult{}, ports.ErrSCMRejected
	}
	*f.now = time.Now().UTC().Add(-time.Second)
	return f.automaticOrdinarySCM.MergePullRequest(ctx, r)
}

type ordinaryEventFixture struct {
	db        *sqlite.Store
	project   string
	worker    domain.SessionRecord
	pr        domain.PullRequest
	provider  *ordinaryEventProvider
	grant     OperatorMergeGrant
	reviewRun domain.ReviewRun
	qaRun     domain.QARun
	dir       string
}

func newOrdinaryEventFixture(t *testing.T) *ordinaryEventFixture {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	db, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	f := &ordinaryEventFixture{db: db, dir: dir, project: "exact-project"}
	t.Cleanup(func() {
		if f.db != nil {
			_ = f.db.Close()
		}
	})
	now := time.Now().UTC()
	pr, scm := mergeableActionFixture()
	if err := db.UpsertProject(ctx, domain.ProjectRecord{ID: f.project, Path: t.TempDir(), RepoOriginURL: "https://github.com/acme/widgets.git", RegisteredAt: now.Add(-3 * time.Hour), Config: domain.ProjectConfig{QAMode: "auto"}}); err != nil {
		t.Fatal(err)
	}
	worker, err := db.CreateSession(ctx, domain.SessionRecord{ProjectID: domain.ProjectID(f.project), Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, CreatedAt: now.Add(-2 * time.Hour), UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	pr.SessionID, pr.ProviderID, pr.BaseSHA, pr.TargetBranch, pr.Author = worker.ID, "fixture-native-pr", strings.Repeat("b", 40), "main", "acme"
	pr.ObservedAt, pr.LastSeenAt, pr.ProviderState = now, now, "OPEN"
	pr.CI = domain.CIPending
	pr.Review = domain.ReviewNone
	if err := db.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if err := db.TouchPRSeen(ctx, pr.URL, now); err != nil {
		t.Fatal(err)
	}
	scm.observation.Provider, scm.observation.Host, scm.observation.Repo = pr.Provider, pr.Host, pr.Repo
	scm.observation.PR.ProviderID, scm.observation.PR.BaseSHA, scm.observation.PR.Author = pr.ProviderID, pr.BaseSHA, pr.Author
	scm.observation.PR.TargetBranch, scm.observation.PR.State = pr.TargetBranch, "open"
	scm.observation.CI.Summary = string(domain.CIPending)
	scm.observation.Review.Decision, scm.review.Decision = string(domain.ReviewNone), string(domain.ReviewNone)
	reviewer := domain.Review{ID: "exact-reviewer", SessionID: worker.ID, ProjectID: worker.ProjectID, Harness: domain.ReviewerClaudeCode, PRURL: pr.URL, ReviewerLaunchID: "review-launch", InterfaceMode: domain.ReviewerInterfaceTUI, CreatedAt: now.Add(-90 * time.Minute), UpdatedAt: now}
	if err := db.UpsertReview(ctx, reviewer); err != nil {
		t.Fatal(err)
	}
	reviewRun := domain.ReviewRun{ID: "exact-review", ReviewID: reviewer.ID, SessionID: worker.ID, Harness: reviewer.Harness, PRURL: pr.URL, TargetSHA: pr.HeadSHA, Status: domain.ReviewRunRunning, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(-time.Hour)}
	if err := db.InsertReviewRun(ctx, reviewRun); err != nil {
		t.Fatal(err)
	}
	if ok, err := db.StartReviewRun(ctx, reviewRun.ID, reviewer.ID, worker.ID, reviewer.ReviewerLaunchID); err != nil || !ok {
		t.Fatalf("start review: %v %v", ok, err)
	}
	qa, err := db.CreateSession(ctx, domain.SessionRecord{ProjectID: worker.ProjectID, Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, ReviewOnly: true, Metadata: domain.SessionMetadata{TaskRole: domain.TaskRoleQA}, CreatedAt: now.Add(-29 * time.Minute), UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	qaRun := domain.QARun{ID: "exact-qa", SessionID: worker.ID, QASessionID: qa.ID, PRURL: pr.URL, TargetSHA: pr.HeadSHA, Status: domain.ReviewRunRunning, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(-30 * time.Minute)}
	if err := db.InsertQARun(ctx, qaRun); err != nil {
		t.Fatal(err)
	}
	f.worker, f.pr, f.reviewRun, f.qaRun = worker, pr, reviewRun, qaRun
	f.provider = &ordinaryEventProvider{automaticOrdinarySCM: &automaticOrdinarySCM{fakeSCMAction: scm, now: &now}, login: "acme", accountID: 6789, previewAuthor: "acme", previewAuthorID: 6789, repositoryID: 12345}
	f.grant = OperatorMergeGrant{Owner: "acme", Project: f.project, Revision: "explicit-one-shot", Worker: worker.ID, WorkerCreatedAt: worker.CreatedAt, ApprovedAt: now.Add(-time.Minute), ExpiresAt: now.Add(time.Hour), RepositoryID: 12345, OwnerAccountID: 6789, AllowExpectedHeadOnly: true, Subject: domain.WorkflowCheckSubject{Provider: pr.Provider, Host: pr.Host, Repository: pr.Repo, ProviderPRID: pr.ProviderID, PRURL: pr.URL, Number: pr.Number, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA, TargetBranch: pr.TargetBranch}}
	return f
}
func (f *ordinaryEventFixture) cdcAfter(t *testing.T, seq int64, kind cdc.EventType) cdc.Event {
	t.Helper()
	es, err := f.db.EventsAfter(t.Context(), seq, 100)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(es) - 1; i >= 0; i-- {
		if es[i].Type == kind && es[i].SessionID == string(f.worker.ID) {
			return es[i]
		}
	}
	t.Fatalf("no committed CDC %s after %d: %+v", kind, seq, es)
	return cdc.Event{}
}
func (f *ordinaryEventFixture) advance(t *testing.T, stage byte, e *ordinaryMergeEvents) {
	t.Helper()
	ctx := t.Context()
	seq, err := f.db.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	switch stage {
	case 'C':
		f.pr.CI = domain.CIPassing
		f.provider.observation.CI.Summary = string(domain.CIPassing)
		f.pr.ObservedAt = time.Now().UTC()
		if err := f.db.WriteSCMObservation(ctx, f.pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
		if e != nil {
			e.observe(f.cdcAfter(t, seq, cdc.EventPRUpdated))
		}
	case 'R':
		if ok, err := f.db.UpdateReviewRunResult(ctx, f.reviewRun.ID, domain.ReviewRunComplete, domain.VerdictApproved, "synthetic exact review", "[]", "", false); err != nil || !ok {
			t.Fatalf("review: %v %v", ok, err)
		}
		if e != nil {
			e.observe(f.cdcAfter(t, seq, cdc.EventReviewRunUpdated))
		}
	case 'Q':
		wake := func(h qasvc.CommittedResultHint) {
			if e != nil {
				e.qa(h)
			}
		}
		q := qasvc.New(f.db, qasvc.WithCommittedResultWake(wake))
		scenarios := []domain.QAScenario{{Title: "exact", Action: "test", Expected: "works", Actual: "observed", Evidence: "synthetic check", Outcome: domain.QAVerdictPassed}}
		if _, err := q.Submit(ctx, f.worker.ID, f.qaRun.ID, f.pr.URL, f.pr.HeadSHA, scenarios); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatalf("bad stage %c", stage)
	}
}
func (f *ordinaryEventFixture) terminal(t *testing.T, stamp time.Time) cdc.Event {
	t.Helper()
	ctx := t.Context()
	seq, err := f.db.LatestSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := f.pr
	p.Merged = true
	p.ProviderState = "MERGED"
	p.MergeCommitSHA = f.provider.observation.PR.MergeCommitSHA
	p.MergedAtProvider = f.provider.observation.PR.MergedAtProvider
	p.ObservedAt = stamp
	p.LastSeenAt = stamp
	// Emulate the normal observer's committed terminal record, not a write by
	// the automatic consumer. Independent fresh provider read still required.
	if err := f.db.WriteSCMObservation(ctx, p, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	es, err := f.db.EventsAfter(ctx, seq, 100)
	if err != nil {
		t.Fatal(err)
	}
	for i := len(es) - 1; i >= 0; i-- {
		if es[i].Type == cdc.EventPRUpdated && es[i].SessionID == string(f.worker.ID) {
			return es[i]
		}
	}
	return cdc.Event{}
}

func TestOrdinaryMergeAllCommittedGateOrderings(t *testing.T) {
	for _, order := range []string{"CRQ", "CQR", "RCQ", "RQC", "QCR", "QRC"} {
		t.Run(order, func(t *testing.T) {
			f := newOrdinaryEventFixture(t)
			ctx := t.Context()
			type outcome struct {
				r   automaticMergePassResult
				err error
			}
			results := make(chan outcome, 4)
			run := func(startup bool) func(context.Context) bool {
				return func(ctx context.Context) bool {
					r, err := runOrdinaryMergeEvent(ctx, f.db, f.provider, f.grant, startup)
					results <- outcome{r, err}
					return r.Settled
				}
			}
			e := startOrdinaryMergeEvents(ctx, &f.grant, run(true), run(false))
			if e == nil {
				t.Fatal("valid test grant refused")
			}
			defer e.stop()
			consume := func() outcome {
				t.Helper()
				select {
				case r := <-results:
					return r
				case <-time.After(5 * time.Second):
					t.Fatal("committed event not handled")
					return outcome{}
				}
			}
			if r := consume(); r.err != nil || r.r.Attempted {
				t.Fatalf("startup wrote: %+v", r)
			}
			e.ready()
			for i, stage := range []byte(order) {
				f.advance(t, stage, e)
				result := consume()
				if result.err != nil {
					t.Fatal(result.err)
				}
				if i < 2 && (result.r.Attempted || f.provider.mergeCalls != 0) {
					t.Fatalf("early merge stage %c: %+v calls %d", stage, result, f.provider.mergeCalls)
				}
				if i == 2 && (!result.r.Attempted || result.r.Settled || f.provider.mergeCalls != 1) {
					t.Fatalf("expected one effect awaiting ordinary projection: %+v calls %d", result, f.provider.mergeCalls)
				}
			}
			if f.provider.request.ExpectedHeadSHA != f.pr.HeadSHA || f.provider.request.Method != ports.SCMMergeSquash {
				t.Fatal("not ordinary exact head")
			}
			row, found, err := f.db.GetPR(ctx, f.pr.URL)
			if err != nil || !found || row.Merged {
				t.Fatal("automatic consumer altered terminal projection")
			}
			pending, found, err := f.db.PendingPRMergeIntent(ctx, ordinaryJournalScope(f.grant.scope()))
			if err != nil || !found {
				t.Fatal("effect has no durable pending intent")
			}
			// Old observer timestamp cannot be re-stamped or used to release the slot.
			old := f.terminal(t, pending.ReservedAt.Add(-time.Nanosecond))
			e.observe(old)
			if r := consume(); r.err != nil || r.r.Attempted || r.r.Settled {
				t.Fatalf("old observer row settled: %+v", r)
			}
			// Restart physical SQLite before final readback on one order: startup
			// cannot issue another write, but can reconcile exact terminal facts.
			if order == "QRC" {
				e.stop()
				if err := f.db.Close(); err != nil {
					t.Fatal(err)
				}
				f.db, err = sqlite.Open(f.dir)
				if err != nil {
					t.Fatal(err)
				}
				f.terminal(t, time.Now().UTC())
				e = startOrdinaryMergeEvents(ctx, &f.grant, run(true), run(false))
				if e == nil {
					t.Fatal("restart actor refused")
				}
				defer e.stop()
			} else {
				// Same terminal fact with the actual later ordinary observation cursor.
				f.terminal(t, time.Now().UTC())
				e.signal(f.worker.ID, f.pr.URL)
			}
			if r := consume(); r.err != nil || r.r.Attempted || !r.r.Settled || f.provider.mergeCalls != 1 {
				t.Fatalf("terminal settlement failed: %+v writes=%d", r, f.provider.mergeCalls)
			}
			select {
			case <-e.done:
			case <-time.After(5 * time.Second):
				t.Fatal("one-shot actor did not stop")
			}
			e.qa(qasvc.CommittedResultHint{WorkerID: f.worker.ID, PRURL: f.pr.URL, RunID: f.qaRun.ID, TargetSHA: f.pr.HeadSHA})
			if _, found, err := f.db.PendingPRMergeIntent(ctx, ordinaryJournalScope(f.grant.scope())); err != nil || found {
				t.Fatalf("terminal still pending: %v %v", found, err)
			}
			if f.provider.mergeCalls != 1 {
				t.Fatal("duplicate provider effect")
			}
		})
	}
}

func TestOrdinaryMergeEventScopeAndDirtyWake(t *testing.T) {
	f := newOrdinaryEventFixture(t)
	// Disabled or malformed grant never starts a consumer.
	for _, name := range []string{"nil", "foreign repo", "wrong number", "uppercase SHA", "zero head", "missing worker birth", "missing owner ID", "expired before approval", "missing target", "not head only"} {
		t.Run(name, func(t *testing.T) {
			g := f.grant
			p := &g
			switch name {
			case "nil":
				p = nil
			case "foreign repo":
				g.Subject.Repository = "other/widgets"
			case "wrong number":
				g.Subject.Number++
			case "uppercase SHA":
				g.Subject.HeadSHA = strings.ToUpper(g.Subject.HeadSHA)
			case "zero head":
				g.Subject.HeadSHA = strings.Repeat("0", 40)
			case "missing worker birth":
				g.WorkerCreatedAt = time.Time{}
			case "missing owner ID":
				g.OwnerAccountID = 0
			case "expired before approval":
				g.ExpiresAt = g.ApprovedAt
			case "missing target":
				g.Subject.TargetBranch = ""
			case "not head only":
				g.AllowExpectedHeadOnly = false
			}
			if e := startOrdinaryMergeEvents(t.Context(), p, func(context.Context) bool { t.Error("unexpected startup"); return false }, func(context.Context) bool { t.Error("unexpected pass"); return false }); e != nil {
				e.stop()
				t.Fatal("bad grant accepted")
			}
		})
	}
	entered := make(chan struct{}, 2)
	release := make(chan struct{}, 2)
	started := make(chan struct{})
	e := startOrdinaryMergeEvents(t.Context(), &f.grant, func(context.Context) bool { close(started); return false }, func(ctx context.Context) bool {
		entered <- struct{}{}
		select {
		case <-release:
		case <-ctx.Done():
		}
		return false
	})
	if e == nil {
		t.Fatal("no consumer")
	}
	defer e.stop()
	<-started
	e.ready()
	good := cdc.Event{Seq: 1, ProjectID: f.project, SessionID: string(f.worker.ID), Type: cdc.EventPRUpdated, Payload: json.RawMessage(fmt.Sprintf("{\"url\":%q}", f.pr.URL))}
	wrong := good
	wrong.ProjectID = "other"
	e.observe(wrong)
	wrong = good
	wrong.SessionID = "other"
	e.observe(wrong)
	wrong = good
	wrong.Payload = json.RawMessage("{\"url\":\"https://github.com/other/repo/pull/42\"}")
	e.observe(wrong)
	e.qa(qasvc.CommittedResultHint{WorkerID: f.worker.ID, RunID: f.qaRun.ID, PRURL: f.pr.URL, TargetSHA: strings.Repeat("f", 40)})
	if len(e.wake) != 0 || len(entered) != 0 {
		t.Fatal("foreign or stale hint woke consumer")
	}
	e.observe(good)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("no exact wake")
	}
	for i := 0; i < 100; i++ {
		e.observe(good)
	}
	if len(e.wake) != 1 {
		t.Fatal("dirty bit lost or unbounded")
	}
	release <- struct{}{}
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("wake during active pass lost")
	}
	release <- struct{}{}
}

func TestOrdinaryMergeFreshnessCASExactAndMonotonic(t *testing.T) {
	f := newOrdinaryEventFixture(t)
	ctx := t.Context()
	before, ok, err := f.db.GetPR(ctx, f.pr.URL)
	if err != nil || !ok {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	for _, name := range []string{"head", "base", "target", "repo", "native PR", "worker", "worker birth", "project"} {
		t.Run(name, func(t *testing.T) {
			s, w, b, p := f.grant.Subject, f.worker.ID, f.worker.CreatedAt, f.project
			switch name {
			case "head":
				s.HeadSHA = strings.Repeat("f", 40)
			case "base":
				s.BaseSHA = strings.Repeat("f", 40)
			case "target":
				s.TargetBranch = "release"
			case "repo":
				s.Repository = "wrong/repo"
			case "native PR":
				s.ProviderPRID = "wrong"
			case "worker":
				w = "wrong"
			case "worker birth":
				b = b.Add(time.Second)
			case "project":
				p = "wrong"
			}
			got, err := f.db.TouchPRSeenForAutomaticMerge(ctx, s, w, b, p, at)
			if err != nil || got {
				t.Fatalf("mismatch touched cursor: %v %v", got, err)
			}
			after, found, err := f.db.GetPR(ctx, f.pr.URL)
			if err != nil || !found || !after.LastSeenAt.Equal(before.LastSeenAt) {
				t.Fatal("mismatch mutated cursor")
			}
		})
	}
	got, err := f.db.TouchPRSeenForAutomaticMerge(ctx, f.grant.Subject, f.worker.ID, f.worker.CreatedAt, f.project, at)
	if err != nil || !got {
		t.Fatalf("exact failed: %v %v", got, err)
	}
	got, err = f.db.TouchPRSeenForAutomaticMerge(ctx, f.grant.Subject, f.worker.ID, f.worker.CreatedAt, f.project, before.LastSeenAt)
	if err != nil || !got {
		t.Fatal("exact older proof should not regress")
	}
	after, found, err := f.db.GetPR(ctx, f.pr.URL)
	if err != nil || !found || !after.LastSeenAt.Equal(at) || !after.ObservedAt.Equal(before.ObservedAt) {
		t.Fatal("wrong cursor or rewrote observation")
	}
}
func TestOrdinaryMergeRefusalAndOneShotPending(t *testing.T) {
	for _, name := range []string{"expired", "wrong account", "preview mismatch", "provider refusal"} {
		t.Run(name, func(t *testing.T) {
			f := newOrdinaryEventFixture(t)
			for _, stage := range []byte("CRQ") {
				f.advance(t, stage, nil)
			}
			switch name {
			case "expired":
				f.grant.ExpiresAt = time.Now().Add(-time.Second)
			case "wrong account":
				f.provider.login = "other"
			case "preview mismatch":
				f.provider.previewMismatch = true
			case "provider refusal":
				f.provider.reject = true
			}
			r, err := runOrdinaryMergeEvent(t.Context(), f.db, f.provider, f.grant, false)
			if name != "provider refusal" {
				if err != nil || r.Attempted || f.provider.mergeCalls != 0 {
					t.Fatalf("invalid scope attempted: %+v %v", r, err)
				}
				return
			}
			if err == nil || !r.Attempted || r.Settled || f.provider.mergeCalls != 1 {
				t.Fatalf("expected one refused write: %+v %v", r, err)
			}
			// Durable uncertainty dominates every wake and even another grant revision.
			for i := 0; i < 3; i++ {
				g := f.grant
				if i == 2 {
					g.Revision = "different"
				}
				r, err = runOrdinaryMergeEvent(t.Context(), f.db, f.provider, g, i == 2)
				if err != nil || r.Attempted || r.Settled || f.provider.mergeCalls != 1 {
					t.Fatalf("pending retried: %+v %v", r, err)
				}
			}
			if _, found, err := f.db.PendingPRMergeIntent(t.Context(), ordinaryJournalScope(f.grant.scope())); err != nil || !found {
				t.Fatal("refusal released durable pending")
			}
		})
	}
}

func TestOrdinaryMergeOperatorArmRequiresReadinessAndExactGrant(t *testing.T) {
	for _, name := range []string{"not armed", "armed exact", "armed stale", "disabled"} {
		t.Run(name, func(t *testing.T) {
			f := newOrdinaryEventFixture(t)
			for _, stage := range []byte("CRQ") {
				f.advance(t, stage, nil)
			}
			if name == "disabled" {
				hooks := StartOrdinaryMerge(t.Context(), f.db, nil, nil, nil)
				if hooks.QA != nil || hooks.Observe != nil || hooks.Ready != nil || hooks.PRCommitted != nil {
					t.Fatal("default enabled")
				}
				hooks.Stop()
				return
			}
			f.grant.ArmExistingEligible = name != "not armed"
			if name == "armed stale" {
				f.grant.Subject.HeadSHA = strings.Repeat("f", 40)
			}
			startup := make(chan automaticMergePassResult, 1)
			out := make(chan automaticMergePassResult, 2)
			e := startOrdinaryMergeEvents(t.Context(), &f.grant, func(ctx context.Context) bool {
				r, err := runOrdinaryMergeEvent(ctx, f.db, f.provider, f.grant, true)
				if err != nil {
					t.Error(err)
				}
				startup <- r
				return r.Settled
			}, func(ctx context.Context) bool {
				r, err := runOrdinaryMergeEvent(ctx, f.db, f.provider, f.grant, false)
				if err != nil {
					t.Error(err)
				}
				out <- r
				return r.Settled
			})
			if e == nil {
				t.Fatal("could not start actor")
			}
			defer e.stop()
			select {
			case r := <-startup:
				if r.Attempted {
					t.Fatal("startup attempted write")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("startup not completed")
			}
			if len(e.wake) != 0 || len(out) != 0 || f.provider.mergeCalls != 0 {
				t.Fatal("startup unexpectedly armed")
			}
			e.ready()
			e.ready()
			if name == "not armed" {
				// No preexisting gate event has been passed into this actor. Readiness
				// without an explicit arm cannot generate a dirty bit.
				if len(e.wake) != 0 || len(out) != 0 || f.provider.mergeCalls != 0 {
					t.Fatal("readiness without arm evaluated old facts")
				}
				return
			}
			select {
			case got := <-out:
				if name == "armed exact" {
					if !got.Attempted || f.provider.mergeCalls != 1 {
						t.Fatalf("explicit exact arm did not pass: %+v", got)
					}
				} else if got.Attempted || f.provider.mergeCalls != 0 {
					t.Fatalf("stale arm wrote: %+v", got)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("explicit arm lost")
			}
			if len(e.wake) != 0 || len(out) != 0 {
				t.Fatal("duplicate readiness rearmed actor")
			}
		})
	}
}

func TestOrdinaryMergeOwnerAuthorship(t *testing.T) {
	for _, name := range []string{"owner exact", "foreign fresh", "unknown fresh", "malformed fresh", "foreign stored", "native account replacement", "foreign preview author", "same login replacement ID", "final fresh replacement author", "final preview replacement ID"} {
		t.Run(name, func(t *testing.T) {
			f := newOrdinaryEventFixture(t)
			for _, stage := range []byte("CRQ") {
				f.advance(t, stage, nil)
			}
			sawFinal := false
			switch name {
			case "foreign fresh":
				f.provider.observation.PR.Author = "foreign"
			case "unknown fresh":
				f.provider.observation.PR.Author = ""
			case "malformed fresh":
				f.provider.observation.PR.Author = " acme "
			case "foreign stored":
				f.pr.Author = "foreign"
				if err := f.db.WriteSCMObservation(t.Context(), f.pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
					t.Fatal(err)
				}
			case "native account replacement":
				f.provider.accountID++
			case "foreign preview author":
				f.provider.previewAuthor = "foreign"
			case "same login replacement ID":
				f.provider.previewAuthorID++
			case "final fresh replacement author":
				f.provider.beforeFetch = func(n int) {
					// Two source+gate refreshes, then the ordinary ActionService's
					// own immediately-prewrite refresh. Refuse even a transient
					// contradiction which a later source read would not repeat.
					if n == 5 {
						sawFinal = true
						f.provider.observation.PR.Author = "foreign"
					} else {
						f.provider.observation.PR.Author = "acme"
					}
				}
			case "final preview replacement ID":
				f.provider.beforePreview = func(n int) {
					if n == 3 {
						sawFinal = true
						f.provider.previewAuthorID++
					}
				}
			}
			r, err := runOrdinaryMergeEvent(t.Context(), f.db, f.provider, f.grant, false)
			if name == "owner exact" {
				if err != nil || !r.Attempted || f.provider.mergeCalls != 1 {
					t.Fatalf("owner exact failed: %+v %v", r, err)
				}
				return
			}
			if r.Attempted || f.provider.mergeCalls != 0 {
				t.Fatalf("foreign/unknown owner attempted: %+v %v calls=%d", r, err, f.provider.mergeCalls)
			}
			if strings.HasPrefix(name, "final ") && !sawFinal {
				t.Fatalf("final boundary not reached: source fetch=%d preview=%d result=%+v err=%v", f.provider.fetchCalls, f.provider.previewCalls, r, err)
			}
		})
	}
}

func TestOrdinaryMergeCancellationAndObservationErrorRetainSafety(t *testing.T) {
	f := newOrdinaryEventFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	result, err := runOrdinaryMergeEvent(ctx, f.db, f.provider, f.grant, false)
	if !errors.Is(err, context.Canceled) || result.Attempted || f.provider.mergeCalls != 0 {
		t.Fatalf("canceled scope: %+v %v", result, err)
	}
	for _, stage := range []byte("CRQ") {
		f.advance(t, stage, nil)
	}
	result, err = runOrdinaryMergeEvent(t.Context(), f.db, f.provider, f.grant, false)
	if err != nil || !result.Attempted || result.Settled || f.provider.mergeCalls != 1 {
		t.Fatalf("first exact effect: %+v %v", result, err)
	}
	f.terminal(t, time.Now().UTC())
	outage := errors.New("synthetic normalized provider observation error")
	f.provider.observation.Fetched = false
	f.provider.observation.Error = outage
	result, err = runOrdinaryMergeEvent(t.Context(), f.db, f.provider, f.grant, true)
	if !errors.Is(err, outage) || result.Attempted || result.Settled || f.provider.mergeCalls != 1 {
		t.Fatalf("observation error did not retain pending: %+v %v", result, err)
	}
	if _, found, err := f.db.PendingPRMergeIntent(t.Context(), ordinaryJournalScope(f.grant.scope())); err != nil || !found {
		t.Fatal("failed observation released pending intent")
	}
}
