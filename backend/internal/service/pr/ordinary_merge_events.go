package pr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	scmgithub "github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	qasvc "github.com/aoagents/agent-orchestrator/backend/internal/service/qa"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	intentstore "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

// OperatorMergeGrant is a daemon-construction-only operational authorization
// for ONE immutable PR and implementation incarnation. It is not an
// authenticated human identity, a task ReportDone, a bearer token, or an API
// request. There is deliberately no runtime setter/config decoder. A nil
// grant is OFF. Same-UID operational deployment is a separate operator decision.
// The ordinary GitHub provider has an expected-head CAS, not an atomic base CAS.
type OperatorMergeGrant struct {
	Owner, Project, Revision string
	Worker                   domain.SessionID
	WorkerCreatedAt          time.Time
	ApprovedAt, ExpiresAt    time.Time
	RepositoryID             int64
	OwnerAccountID           int64 // immutable native GitHub user ID
	Subject                  domain.WorkflowCheckSubject
	AllowExpectedHeadOnly    bool
	// ArmExistingEligible explicitly authorizes one ready-time wake even if
	// all facts were committed before the daemon was started.
	ArmExistingEligible bool
}

func (g OperatorMergeGrant) valid() bool {
	s := g.Subject
	clean := func(v string) bool { return v != "" && strings.TrimSpace(v) == v && !strings.ContainsRune(v, 0) }
	validTime := func(t time.Time) bool { return !t.IsZero() && time.Unix(0, t.UnixNano()).Equal(t) }
	if !validTime(g.WorkerCreatedAt) || !validTime(g.ApprovedAt) || !validTime(g.ExpiresAt) || !g.AllowExpectedHeadOnly || g.RepositoryID <= 0 || g.OwnerAccountID <= 0 || !clean(g.Owner) || !clean(g.Project) || !clean(g.Revision) || !clean(string(g.Worker)) ||
		g.WorkerCreatedAt.IsZero() || g.ApprovedAt.IsZero() || g.ApprovedAt.Before(g.WorkerCreatedAt) || !g.ExpiresAt.After(g.ApprovedAt) ||
		s.Provider != "github" || s.Host != "github.com" || !clean(s.ProviderPRID) || !clean(s.TargetBranch) ||
		s.Number <= 0 || !validMergePassSHA(s.HeadSHA) || !validMergePassSHA(s.BaseSHA) || len(s.HeadSHA) != len(s.BaseSHA) {
		return false
	}
	owner, name, ok := strings.Cut(s.Repository, "/")
	return ok && owner == g.Owner && clean(name) && !strings.Contains(name, "/") &&
		s.PRURL == fmt.Sprintf("https://github.com/%s/pull/%d", s.Repository, s.Number)
}

func (g OperatorMergeGrant) scope() mergePassScope {
	return mergePassScope{Provider: g.Subject.Provider, Host: g.Subject.Host, RepositoryID: strconv.FormatInt(g.RepositoryID, 10), TargetBranch: g.Subject.TargetBranch}
}
func (g OperatorMergeGrant) revision() mergePassRevision {
	return mergePassRevision{Scope: g.scope(), Number: g.Subject.Number, Head: g.Subject.HeadSHA, Base: g.Subject.BaseSHA}
}
func (g OperatorMergeGrant) ref() ports.SCMPRRef {
	owner, name, _ := strings.Cut(g.Subject.Repository, "/")
	return ports.SCMPRRef{Repo: ports.SCMRepo{Provider: g.Subject.Provider, Host: g.Subject.Host, Owner: owner, Name: name, Repo: g.Subject.Repository}, Number: g.Subject.Number, URL: g.Subject.PRURL}
}
func (g OperatorMergeGrant) proofDigest() string {
	// The operator authorizes this exact immutable target as task eligibility.
	// This does not claim that a worker issued ReportDone or that QA is authenticated.
	g.WorkerCreatedAt = g.WorkerCreatedAt.UTC()
	g.ApprovedAt = g.ApprovedAt.UTC()
	g.ExpiresAt = g.ExpiresAt.UTC()
	b, _ := json.Marshal(g)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

type ordinaryEventJournal struct{ store *sqlite.Store }

func ordinaryJournalScope(scope mergePassScope) intentstore.PRMergeIntentScope {
	return intentstore.PRMergeIntentScope{Provider: scope.Provider, Host: scope.Host, RepositoryID: scope.RepositoryID, TargetBranch: scope.TargetBranch}
}
func (j ordinaryEventJournal) Pending(ctx context.Context, scope mergePassScope) (mergePassIntentRef, bool, error) {
	i, found, err := j.store.PendingPRMergeIntent(ctx, ordinaryJournalScope(scope))
	if err != nil || !found {
		return mergePassIntentRef{}, false, err
	}
	return mergePassIntentRef{ID: i.ID, ProviderPRID: i.PRProviderID, Revision: mergePassRevision{Scope: mergePassScope{Provider: i.Scope.Provider, Host: i.Scope.Host, RepositoryID: i.Scope.RepositoryID, TargetBranch: i.Scope.TargetBranch}, Number: i.Number, Head: i.Head, Base: i.Base}}, true, nil
}
func (j ordinaryEventJournal) Reserve(ctx context.Context, r mergePassReservation) (bool, error) {
	i := r.Intent
	return j.store.ReservePRMergeIntent(ctx, intentstore.PRMergeIntent{ID: i.ID, Scope: ordinaryJournalScope(i.Revision.Scope), PRProviderID: i.ProviderPRID, Number: i.Revision.Number, Head: i.Revision.Head, Base: i.Revision.Base, EvidenceDigest: r.EvidenceDigest, ObservedAt: r.ObservedAt, ReservedAt: r.ReservedAt})
}

// ordinaryMergeEvents has one bounded dirty bit. It never trusts a payload as
// evidence/authority, never blocks a synchronous CDC callback and never
// starts an independent timer. Every event re-reads all gates. A wake while
// a pass runs leaves a dirty bit for another serialized pass.
type ordinaryMergeEvents struct {
	grant     OperatorMergeGrant
	ctx       context.Context
	wake      chan struct{}
	cancel    context.CancelFunc
	done      chan struct{}
	readiness chan struct{}
	readyOnce sync.Once
}

func startOrdinaryMergeEvents(ctx context.Context, g *OperatorMergeGrant, reconcileStartup func(context.Context) bool, pass func(context.Context) bool) *ordinaryMergeEvents {
	if ctx == nil || ctx.Err() != nil || g == nil || !g.valid() || reconcileStartup == nil || pass == nil {
		return nil
	}
	ctx, cancel := context.WithCancel(ctx)
	e := &ordinaryMergeEvents{grant: *g, ctx: ctx, wake: make(chan struct{}, 1), cancel: cancel, done: make(chan struct{}), readiness: make(chan struct{})}
	go func() {
		defer close(e.done)
		defer cancel()
		// Startup can only reconcile an existing pending intent, never create one.
		if reconcileStartup(ctx) {
			return
		}
		// The native listener and startup safety/background recovery must be
		// ready before any merge dispatch. Earlier committed events may
		// coalesce, but they cannot act during recovery.
		select {
		case <-ctx.Done():
			return
		case <-e.readiness:
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-e.wake:
				if ctx.Err() != nil {
					return
				}
				if pass(ctx) {
					return
				}
			}
		}
	}()
	return e
}

// ready is called only by trusted daemon startup wiring after successful
// readiness. A compiled explicit arm is a separate single exact scope wake;
// ordinary startup alone never evaluates old green facts.
func (e *ordinaryMergeEvents) ready() {
	if e == nil {
		return
	}
	e.readyOnce.Do(func() {
		if e.grant.ArmExistingEligible {
			e.signal(e.grant.Worker, e.grant.Subject.PRURL)
		}
		close(e.readiness)
	})
}
func (e *ordinaryMergeEvents) stop() {
	if e == nil {
		return
	}
	e.cancel()
	<-e.done
}
func (e *ordinaryMergeEvents) signal(worker domain.SessionID, url string) {
	if e == nil || e.ctx.Err() != nil || worker != e.grant.Worker || url != e.grant.Subject.PRURL {
		return
	}
	select {
	case e.wake <- struct{}{}:
	default:
	}
}
func (e *ordinaryMergeEvents) qa(h qasvc.CommittedResultHint) {
	if e == nil || h.RunID == "" || h.TargetSHA != e.grant.Subject.HeadSHA {
		return
	}
	e.signal(h.WorkerID, h.PRURL)
}
func (e *ordinaryMergeEvents) observe(ev cdc.Event) {
	if e == nil || ev.Seq <= 0 || ev.SessionID != string(e.grant.Worker) || ev.ProjectID != e.grant.Project || len(ev.Payload) > 4096 {
		return
	}
	var p struct {
		URL string `json:"url"`
		PR  string `json:"pr"`
	}
	switch ev.Type {
	case cdc.EventPRCreated, cdc.EventPRUpdated, cdc.EventPRSessionChanged, cdc.EventReviewRunUpdated:
		if json.Unmarshal(ev.Payload, &p) != nil {
			return
		}
	default:
		return
	}
	url := p.URL
	if ev.Type == cdc.EventReviewRunUpdated {
		url = p.PR
	}
	e.signal(domain.SessionID(ev.SessionID), url)
}

// OrdinaryMergeHooks connects existing committed QA, review/PR CDC and SCM
// observer callbacks. Zero is disabled. None is a public request handler.
type OrdinaryMergeHooks struct {
	QA          func(qasvc.CommittedResultHint)
	Observe     func(cdc.Event)
	PRCommitted func(domain.SessionID, string)
	Stop        func()
	Ready       func()
}

// StartOrdinaryMerge is called only at daemon construction with an explicit
// one-shot grant. It cannot authorize itself from event data or the profile.
// Reuse the native provider's permission/check gate and durable merge journal.
func StartOrdinaryMerge(ctx context.Context, db *sqlite.Store, grant *OperatorMergeGrant, providerFactory func() (*scmgithub.Provider, error), logger *slog.Logger) OrdinaryMergeHooks {
	if db == nil || grant == nil || !grant.valid() || providerFactory == nil {
		return OrdinaryMergeHooks{Stop: func() {}}
	}
	if logger == nil {
		logger = slog.Default()
	}
	g := *grant
	run := func(ctx context.Context, startup bool) bool {
		provider, err := providerFactory()
		if err != nil || provider == nil {
			logger.Warn("automatic merge provider unavailable")
			return false
		}
		result, err := runOrdinaryMergeEvent(ctx, db, githubOrdinaryMergeProvider{provider}, g, startup)
		logger.Info("automatic merge event", "pr", g.Subject.PRURL, "head", g.Subject.HeadSHA, "startup", startup, "reason", result.Reason, "attempted", result.Attempted, "settled", result.Settled, "error", err != nil)
		return result.Settled
	}
	e := startOrdinaryMergeEvents(ctx, &g, func(ctx context.Context) bool { return run(ctx, true) }, func(ctx context.Context) bool { return run(ctx, false) })
	if e == nil {
		return OrdinaryMergeHooks{Stop: func() {}}
	}
	return OrdinaryMergeHooks{QA: e.qa, Observe: e.observe, PRCommitted: e.signal, Stop: e.stop, Ready: e.ready}
}

type ordinaryMergeProvider interface {
	actionReader
	ports.SCMMerger
	ports.SCMMergePreviewReader
	ports.GitHubRepositoryResolver
	ReadAuthenticatedMergeOwner(context.Context) (ports.SCMMergeOwnerIdentity, error)
}

type githubOrdinaryMergeProvider struct{ *scmgithub.Provider }

func (p githubOrdinaryMergeProvider) ResolveGitHubRepository(ctx context.Context, owner, name string) (ports.GitHubRepository, error) {
	// Fresh resolver per authoritative read; never use cached stale-good data.
	return scmgithub.NewRepoResolver(p.Provider).ResolveGitHubRepository(ctx, owner, name)
}

func runOrdinaryMergeEvent(ctx context.Context, db *sqlite.Store, provider ordinaryMergeProvider, g OperatorMergeGrant, startup bool) (automaticMergePassResult, error) {
	hold := automaticMergePassResult{Reason: "operator_scope_unverified"}
	if db == nil || provider == nil || ctx == nil || !g.valid() {
		return hold, nil
	}
	if err := ctx.Err(); err != nil {
		return hold, err
	}
	if g.ApprovedAt.After(time.Now()) {
		return hold, nil
	}
	identity, err := provider.ReadAuthenticatedMergeOwner(ctx)
	if err != nil || !identity.Human || identity.Login != g.Owner || identity.ID != g.OwnerAccountID {
		return hold, err
	}
	subject, scope, revision := g.Subject, g.scope(), g.revision()
	clock := func() time.Time { return time.Now().UTC() }
	journal := ordinaryEventJournal{db}
	intentID := "operator-" + g.proofDigest()
	// Authoritative terminal fact must already have been persisted by the
	// ordinary SCM observer/lifecycle. Do not write a competing PR projection
	// or claim terminal attribution here. A pending intent is never resent.
	reconcile := func(ctx context.Context, i mergePassIntentRef) (bool, error) {
		if i.ID != intentID || i.Revision != revision || i.ProviderPRID != subject.ProviderPRID {
			return false, nil
		}
		// The observer's persisted terminal timestamp is the reconciliation
		// receipt. A later independent provider read confirms its facts but
		// cannot re-stamp it. The SQLite transaction rejects a pre-reservation
		// observation and re-checks the exact row before settlement.
		stored, found, err := db.GetPR(ctx, subject.PRURL)
		if err != nil || !found || stored.Provider != subject.Provider || stored.Host != subject.Host ||
			stored.Repo != subject.Repository || stored.ProviderID != subject.ProviderPRID || stored.Number != subject.Number ||
			stored.HeadSHA != subject.HeadSHA || stored.BaseSHA != subject.BaseSHA || stored.TargetBranch != subject.TargetBranch ||
			stored.ObservedAt.IsZero() || (!stored.Merged && !stored.Closed) {
			return false, err
		}
		ref := g.ref()
		repo, err := provider.ResolveGitHubRepository(ctx, ref.Repo.Owner, ref.Repo.Name)
		if err != nil || repo.ID != g.RepositoryID || repo.FullName != subject.Repository {
			return false, err
		}
		observedAt := clock()
		rows, err := provider.FetchPullRequests(ctx, []ports.SCMPRRef{ref})
		if err != nil || len(rows) != 1 {
			return false, err
		}
		o := rows[0]
		p := o.PR
		if o.Error != nil {
			return false, o.Error
		}
		if !o.Fetched || o.Provider != subject.Provider || o.Host != subject.Host || o.Repo != subject.Repository ||
			p.URL != subject.PRURL || p.Number != subject.Number || p.ProviderID != subject.ProviderPRID ||
			p.HeadSHA != subject.HeadSHA || p.BaseSHA != subject.BaseSHA || p.TargetBranch != subject.TargetBranch {
			return false, nil
		}
		terminalAt := p.MergedAtProvider
		if p.Closed && !p.Merged {
			terminalAt = p.ClosedAtProvider
		}
		storedTerminalAt := stored.MergedAtProvider
		if stored.Closed && !stored.Merged {
			storedTerminalAt = stored.ClosedAtProvider
		}
		if (!p.Merged && !p.Closed) || (p.Merged && p.Closed) || terminalAt.IsZero() ||
			stored.ObservedAt.Before(terminalAt) || observedAt.Before(stored.ObservedAt) ||
			!storedTerminalAt.Equal(terminalAt) || stored.Merged != p.Merged || stored.Closed != p.Closed ||
			stored.ProviderState != p.ProviderState || stored.MergeCommitSHA != p.MergeCommitSHA {
			return false, nil
		}
		return db.ReconcilePRMergeIntent(ctx, intentstore.PRMergeReadback{IntentID: i.ID, Scope: ordinaryJournalScope(scope), PRProviderID: subject.ProviderPRID, Number: subject.Number, Head: p.HeadSHA, Base: p.BaseSHA, ProviderState: p.ProviderState, MergeCommit: p.MergeCommitSHA, ObservedAt: stored.ObservedAt, TerminalAt: terminalAt, Authoritative: true, Merged: p.Merged, Closed: p.Closed}, clock())
	}
	if startup {
		pending, found, err := journal.Pending(ctx, scope)
		if err != nil || !found {
			return automaticMergePassResult{Reason: "startup_reconciliation_only"}, err
		}
		return (automaticMergeController{reconcile: reconcile}).reconcileOnly(ctx, pending, false)
	}
	// Current grant binds worker incarnation to actual project and exact PR.
	// The project origin/canonical repo are re-read for EVERY source pass.
	policy := ordinaryStoredQAPolicy{Enabled: true, InternalReview: true, RequireOwnerAuthorship: true, Grant: automaticMergeOwnerGrant{Enabled: true, AllowExpectedHeadOnly: true, OwnerID: g.Owner, ProjectID: g.Project, WorkerID: g.Worker, WorkerCreatedAt: g.WorkerCreatedAt, Revision: g.Revision, RepositoryID: scope.RepositoryID, Subject: subject}}
	svc := NewActionService(ActionDeps{Store: db, Reader: provider, Merger: provider, Clock: clock})
	req := MergeRequest{PRID: strconv.Itoa(subject.Number), PRURL: subject.PRURL, ExpectedHeadSHA: subject.HeadSHA}
	previewReq := ports.SCMMergePreviewRequest{PR: g.ref(), RepositoryID: g.RepositoryID, ProviderPRID: subject.ProviderPRID, HeadSHA: subject.HeadSHA, BaseSHA: subject.BaseSHA, TargetBranch: subject.TargetBranch, ExpectedAuthorLogin: g.Owner, ExpectedAuthorID: g.OwnerAccountID}
	source := func(ctx context.Context, current mergePassScope, started time.Time) (automaticMergeSnapshot, error) {
		if current != scope || !clock().Before(g.ExpiresAt) {
			return automaticMergeSnapshot{}, nil
		}
		// Recheck identity after the grant is first read and at every final proof.
		id, err := provider.ReadAuthenticatedMergeOwner(ctx)
		if err != nil || !id.Human || id.Login != g.Owner || id.ID != g.OwnerAccountID {
			return automaticMergeSnapshot{}, err
		}
		project, found, err := db.GetProject(ctx, g.Project)
		if err != nil || !found || project.ID != g.Project || !project.ArchivedAt.IsZero() || (project.Config.QAMode != "auto" && project.Config.QAMode != "manual") {
			return automaticMergeSnapshot{}, err
		}
		matchesRepo := func(raw string) bool {
			r, err := domain.ParseRepositoryIdentity(raw)
			return err == nil && r.Provider == subject.Provider && r.Host == subject.Host && r.Namespace+"/"+r.Name == subject.Repository
		}
		if !matchesRepo(project.RepoOriginURL) || (project.Config.CanonicalRepoURL != "" && !matchesRepo(project.Config.CanonicalRepoURL)) {
			return automaticMergeSnapshot{}, nil
		}
		ok, err := svc.automaticMergeOwnerScope(ctx, subject, policy.Grant)
		if err != nil || !ok {
			return automaticMergeSnapshot{}, err
		}
		preview, err := provider.ReadMergePreview(ctx, previewReq)
		if err != nil {
			return automaticMergeSnapshot{}, err
		}
		if preview.Request != previewReq || preview.ObservedAt.Before(started) {
			return automaticMergeSnapshot{}, nil
		}
		checks := svc.evaluateOrdinaryAutomaticMergeChecks(ctx, req, nil, &policy)
		if checks.Subject != subject || len(checks.Checks) != 3 {
			return automaticMergeSnapshot{}, nil
		}
		for _, c := range checks.Checks {
			if c.State != domain.WorkflowCheckPass {
				return automaticMergeSnapshot{}, nil
			}
		}
		verified := clock()
		if !verified.Before(g.ExpiresAt) {
			return automaticMergeSnapshot{}, nil
		}
		// The preview and all three gates were freshly verified for this
		// immutable subject. Advance only the exact existing open row's
		// monotonic cursor, using the conservative preview read timestamp.
		// Do not stamp a replacement worker, head, base or target.
		matched, err := db.TouchPRSeenForAutomaticMerge(ctx, subject, g.Worker, g.WorkerCreatedAt, g.Project, preview.ObservedAt)
		if err != nil || !matched {
			return automaticMergeSnapshot{}, err
		}
		proof := &mergePassProof{Revision: revision, VerifiedAt: verified}
		grant := policy.Grant
		grant.VerifiedAt = verified
		return automaticMergeSnapshot{Input: mergePassInput{Scope: scope, Base: subject.BaseSHA, StartedAt: started, ObservedAt: preview.ObservedAt, Authoritative: true, Candidates: []mergePassCandidate{{Revision: revision, Open: true, Mergeable: true, Policy: proof, Task: proof, CI: proof, Review: proof, QA: proof, HumanRequirement: mergePassHumanNotRequired}}}, Evidence: map[mergePassRevision]mergePassEvidence{revision: {ProviderPRID: subject.ProviderPRID, Digest: g.proofDigest()}}, Bindings: map[mergePassRevision]automaticMergeBinding{revision: {Subject: subject, PreviewTree: preview.PreviewTree, PreviewVerifiedAt: preview.ObservedAt, Grant: &grant}}}, nil
	}
	return svc.automaticMergePass(ctx, scope, intentID, automaticMergeController{mode: automaticMergeExpectedHeadOnly, recordedQA: &policy, journal: journal, observe: source, reconcile: reconcile, clock: clock}, AutomaticCheckVerifiers{})
}
