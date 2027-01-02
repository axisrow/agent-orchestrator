package pr

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// This internal controller is an event consumer, not an event source. A future
// trusted daemon binding can invoke one pass on committed PR/check/review/QA
// changes or explicit startup/reconnect. There is no timer, listener, public
// entrypoint, or production dependency injection here.
//
// The existing manual ActionService.Merge has only a provider head CAS. This
// offline controller can exercise that ordinary route with an explicit
// trusted owner grant for the residual base race, or a stronger verified
// provider capability if one exists. Default is disabled; there is no
// production caller or authorization adapter here. A fresh exact integration
// preview is necessary in both modes but is not an atomic provider base CAS.

type automaticMergeOwnerGrant struct {
	Enabled, AllowExpectedHeadOnly bool
	OwnerID, ProjectID, Revision   string
	WorkerID                       domain.SessionID
	WorkerCreatedAt                time.Time
	RepositoryID                   string
	Subject                        domain.WorkflowCheckSubject
	VerifiedAt                     time.Time
}

type automaticMergeBinding struct {
	Subject domain.WorkflowCheckSubject
	Grant   *automaticMergeOwnerGrant
	// The trusted observation source verifies the same integration preview
	// and base-bound evidence. This is not a new CI status or a local guess.
	PreviewTree       string
	PreviewVerifiedAt time.Time
}

// A package-local daemon policy boundary chooses the execution mode; no
// workflow event/HTTP/CLI parameter can enable it. Zero is safely disabled.
type automaticMergeExecutionMode uint8

const (
	automaticMergeDisabled automaticMergeExecutionMode = iota
	automaticMergeExpectedHeadOnly
	automaticMergeStrictIntegration
)

// The separate trusted provider adapter, not a workflow policy, receipt or
// request argument, must establish this ability. The current head-only GitHub
// adapter cannot provide it. Do not equate a read-before-write with a fence.
type automaticMergeFenceCapability uint8

const (
	automaticMergeFenceUnsupported automaticMergeFenceCapability = iota
	automaticMergeFenceExactIntegration
)

type automaticMergeFenceProof struct {
	Capability   automaticMergeFenceCapability
	Revision     mergePassRevision
	Subject      domain.WorkflowCheckSubject
	VerifiedAt   time.Time
	BoundContext context.Context
}

// An actual implementation must bind this exact integration condition to
// MergePullRequest through the returned context, and enforce it atomically at
// the provider mutation. A local fresh read or a policy boolean is insufficient.
// No current provider implements this internal optional capability.
type automaticMergeIntegrationFencer interface {
	BindAutomaticMergeIntegration(context.Context, domain.WorkflowCheckSubject, string) (context.Context, error)
}

type automaticMergeSnapshot struct {
	Input    mergePassInput
	Evidence map[mergePassRevision]mergePassEvidence
	Bindings map[mergePassRevision]automaticMergeBinding
}

// These dependencies are package-private and daemon-owned. No HTTP, CLI or
// user-supplied event can furnish an owner grant or provider-fence capability.
// Reconcile must use authenticated fresh provider readback, persist the exact
// terminal observation, then call the existing v4 durable intent store.
type automaticMergeController struct {
	mode       automaticMergeExecutionMode
	recordedQA *ordinaryStoredQAPolicy // explicit daemon-owned policy; nil keeps strict verifier
	journal    mergePassJournal
	observe    func(context.Context, mergePassScope, time.Time) (automaticMergeSnapshot, error)
	check      func(context.Context, MergeRequest) domain.WorkflowCheckSet
	ownerScope func(context.Context, domain.WorkflowCheckSubject, automaticMergeOwnerGrant) (bool, error)
	fence      func(context.Context, mergePassRevision, domain.WorkflowCheckSubject) (automaticMergeFenceProof, error)
	merge      func(context.Context, MergeRequest, automaticMergeSelected) (MergeResult, bool, error)
	reconcile  func(context.Context, mergePassIntentRef) (bool, error)
	clock      func() time.Time
}

type automaticMergePassResult struct {
	Reason    string
	IntentID  string
	Attempted bool
	Settled   bool
}

// This is the only ActionService bridge. Current production deliberately has
// no caller with the necessary trusted dependencies or owner tradeoff for
// ordinary head-only dispatch. Manual Merge is untouched.
func (s *ActionService) automaticMergePass(ctx context.Context, scope mergePassScope, intentID string, controller automaticMergeController, verifiers AutomaticCheckVerifiers) (automaticMergePassResult, error) {
	if s == nil {
		return automaticMergePassResult{Reason: "action_unavailable"}, nil
	}
	if controller.recordedQA != nil {
		policy := *controller.recordedQA // immutable for this pass; revalidate current grant below
		controller.recordedQA = &policy
		controller.check = func(ctx context.Context, request MergeRequest) domain.WorkflowCheckSet {
			return s.evaluateOrdinaryAutomaticMergeChecks(ctx, request, verifiers.Review, &policy)
		}
	} else {
		controller.check = func(ctx context.Context, request MergeRequest) domain.WorkflowCheckSet {
			return s.EvaluateAutomaticMergeChecks(ctx, request, verifiers)
		}
	}
	controller.ownerScope = s.automaticMergeOwnerScope
	controller.merge = nil
	if s.merger != nil && s.reader != nil && s.store != nil {
		controller.merge = func(ctx context.Context, request MergeRequest, selected automaticMergeSelected) (MergeResult, bool, error) {
			attempted := false
			result, err := s.mergeWithFinalCheck(ctx, request, func(ctx context.Context, tracked domain.PullRequest, fresh ports.SCMObservation, review ports.SCMReviewObservation) error {
				if err := controller.finalCheck(ctx, selected, tracked, fresh, review); err != nil {
					return err
				}
				// This callback returns directly to the existing provider write.
				attempted = true
				return nil
			})
			return result, attempted, err
		}
	}
	// Optional strict mode requires the same merger object to supply the
	// actual integration fence. The ordinary route makes no such claim.
	controller.fence = nil
	if provider, ok := s.merger.(automaticMergeIntegrationFencer); ok && controller.clock != nil && controller.mode == automaticMergeStrictIntegration {
		controller.fence = func(ctx context.Context, revision mergePassRevision, subject domain.WorkflowCheckSubject) (automaticMergeFenceProof, error) {
			bound, err := provider.BindAutomaticMergeIntegration(ctx, subject, revision.Scope.RepositoryID)
			if err != nil {
				return automaticMergeFenceProof{}, err
			}
			return automaticMergeFenceProof{Capability: automaticMergeFenceExactIntegration, Revision: revision, Subject: subject, VerifiedAt: controller.clock(), BoundContext: bound}, nil
		}
	}
	return controller.run(ctx, scope, intentID)
}

// Bind the trusted grant's implementation worker/project to the actual
// current tracked PR. QASessionID or a matching branch cannot supply this
// scope, and the grant's OwnerID still requires the separate trusted authority.
func (s *ActionService) automaticMergeOwnerScope(ctx context.Context, subject domain.WorkflowCheckSubject, grant automaticMergeOwnerGrant) (bool, error) {
	if s.store == nil || grant.WorkerID == "" {
		return false, nil
	}
	pr, found, err := s.store.GetPR(ctx, subject.PRURL)
	if err != nil {
		return false, err
	}
	if !found || pr.URL != subject.PRURL || pr.Provider != subject.Provider || pr.Host != subject.Host ||
		pr.Repo != subject.Repository || pr.ProviderID != subject.ProviderPRID || pr.Number != subject.Number ||
		pr.TargetBranch != subject.TargetBranch || pr.HeadSHA != subject.HeadSHA || pr.BaseSHA != subject.BaseSHA ||
		pr.Draft || pr.Merged || pr.Closed || pr.SessionID != grant.WorkerID {
		return false, nil
	}
	worker, found, err := s.store.GetSession(ctx, grant.WorkerID)
	if err != nil {
		return false, err
	}
	if !found || worker.ID != grant.WorkerID || string(worker.ProjectID) != grant.ProjectID ||
		worker.CreatedAt.IsZero() || !worker.CreatedAt.Equal(grant.WorkerCreatedAt) ||
		worker.Kind != domain.KindWorker || worker.ReviewOnly || !automaticImplementationRole(worker.Metadata.TaskRole) {
		return false, nil
	}
	project, found, err := s.store.GetProject(ctx, grant.ProjectID)
	if err != nil {
		return false, err
	}
	return found && project.ID == grant.ProjectID && project.ArchivedAt.IsZero(), nil
}

type automaticMergeSelected struct {
	revision     mergePassRevision
	request      MergeRequest
	subject      domain.WorkflowCheckSubject
	evidence     mergePassEvidence
	boundContext context.Context
}

func (c automaticMergeController) run(ctx context.Context, scope mergePassScope, intentID string) (automaticMergePassResult, error) {
	var initial automaticMergeSelected
	var hold string
	source := func(ctx context.Context, scope mergePassScope, started time.Time) (mergePassInput, map[mergePassRevision]mergePassEvidence, error) {
		snapshot, selected, reason, err := c.selectVerified(ctx, scope, started)
		initial, hold = selected, reason
		if err != nil {
			return mergePassInput{}, nil, err
		}
		if reason != "" {
			snapshot.Input.Candidates = nil
			return snapshot.Input, nil, nil
		}
		return snapshot.Input, map[mergePassRevision]mergePassEvidence{selected.revision: selected.evidence}, nil
	}
	prepared, err := prepareMergePass(ctx, scope, intentID, c.journal, source, c.clock)
	if err != nil {
		return automaticMergePassResult{Reason: prepared.Reason}, err
	}
	if prepared.Reconcile != nil {
		// A pending intent dominates this entire pass, including after
		// restart or revocation. Never dispatch it again, even if open.
		return c.reconcileOnly(ctx, *prepared.Reconcile, false)
	}
	if prepared.Reserved == nil {
		if hold != "" {
			return automaticMergePassResult{Reason: hold}, nil
		}
		return automaticMergePassResult{Reason: prepared.Reason}, nil
	}
	intent := prepared.Reserved.Intent
	result := automaticMergePassResult{Reason: "reserved_not_dispatched", IntentID: intent.ID}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	// Re-read every gate after the durable reservation. A revoked grant,
	// changed receipt/base/target, another newly eligible candidate or missing
	// capability cannot use the old reservation. Even definite pre-effect
	// refusal retains the pending intent; v4 has no no-effect release state.
	started := c.clock()
	_, selected, reason, err := c.selectVerified(ctx, intent.Revision.Scope, started)
	if err != nil {
		return result, err
	}
	if reason != "" || selected.revision != initial.revision || selected.request != initial.request || selected.evidence != initial.evidence || selected.revision != intent.Revision ||
		selected.evidence.ProviderPRID != intent.ProviderPRID ||
		selected.evidence.Digest != prepared.Reserved.EvidenceDigest {
		return result, nil
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	// No retry loop here. A timeout, result decoding error or even success
	// remains unresolved until independently read back and durably recorded.
	if !automaticContextUsable(selected.boundContext) {
		return result, nil
	}
	_, attempted, mergeErr := c.merge(selected.boundContext, selected.request, selected)
	reconciled, reconcileErr := c.reconcileOnly(ctx, intent, attempted)
	if reconcileErr != nil {
		return reconciled, reconcileErr
	}
	if reconciled.Settled {
		// Settlement is a provider fact, not attribution of the effect to AO.
		return reconciled, nil
	}
	return reconciled, mergeErr
}

// Blank is the existing documented implementation default; unknown values are not.
func automaticImplementationRole(role domain.TaskRole) bool {
	return role == "" || role == domain.TaskRoleImplementation
}

// finalCheck first rejects a contradictory observation made by the ordinary
// action itself. Then revalidate the exact current grant, scope, preview and
// independent check evidence at the provider boundary. The last read is not
// an atomic base CAS: an external change after it is still a residual race.
func (c automaticMergeController) finalCheck(ctx context.Context, selected automaticMergeSelected, tracked domain.PullRequest, fresh ports.SCMObservation, review ports.SCMReviewObservation) error {
	if !automaticMergeObservationMatches(selected.subject, tracked, fresh, review, c.recordedQA != nil && c.recordedQA.InternalReview) {
		return ErrPRPreconditions
	}
	if c.recordedQA != nil && c.recordedQA.RequireOwnerAuthorship && !ordinaryOwnerAuthorship(c.recordedQA.Grant.OwnerID, tracked, fresh) {
		return ErrPRPreconditions
	}
	started := c.clock()
	_, latest, reason, err := c.selectVerified(ctx, selected.revision.Scope, started)
	if err != nil {
		return err
	}
	if reason != "" || latest.revision != selected.revision || latest.request != selected.request ||
		latest.subject != selected.subject || latest.evidence != selected.evidence {
		return ErrPRPreconditions
	}
	return ctx.Err()
}

func automaticMergeObservationMatches(subject domain.WorkflowCheckSubject, tracked domain.PullRequest, fresh ports.SCMObservation, review ports.SCMReviewObservation, internalReview bool) bool {
	return tracked.URL == subject.PRURL && tracked.Number == subject.Number &&
		tracked.Provider == subject.Provider && tracked.Host == subject.Host && tracked.Repo == subject.Repository &&
		tracked.ProviderID == subject.ProviderPRID && tracked.HeadSHA == subject.HeadSHA &&
		tracked.BaseSHA == subject.BaseSHA && tracked.TargetBranch == subject.TargetBranch &&
		!tracked.Draft && !tracked.Merged && !tracked.Closed &&
		fresh.Fetched && fresh.Error == nil && fresh.Provider == subject.Provider &&
		fresh.Host == subject.Host && fresh.Repo == subject.Repository &&
		fresh.PR.URL == subject.PRURL && fresh.PR.Number == subject.Number && fresh.PR.ProviderID == subject.ProviderPRID &&
		fresh.PR.HeadSHA == subject.HeadSHA && fresh.PR.BaseSHA == subject.BaseSHA && fresh.PR.TargetBranch == subject.TargetBranch &&
		(fresh.PR.BaseRepo == "" || fresh.PR.BaseRepo == subject.Repository) &&
		fresh.PR.State == "open" && !fresh.PR.Draft && !fresh.PR.Merged && !fresh.PR.Closed &&
		fresh.CI.HeadSHA == subject.HeadSHA && fresh.CI.Summary == string(domain.CIPassing) && !fresh.CI.Partial &&
		!fresh.Review.Partial && fresh.Review.Error == nil && !review.Partial && review.Error == nil &&
		((internalReview && ordinaryProviderReviewPermits(fresh, review)) || (!internalReview && fresh.Review.Decision == string(domain.ReviewApproved) && review.Decision == string(domain.ReviewApproved)))
}

func (c automaticMergeController) reconcileOnly(ctx context.Context, intent mergePassIntentRef, attempted bool) (automaticMergePassResult, error) {
	result := automaticMergePassResult{Reason: "pending_reconciliation", IntentID: intent.ID, Attempted: attempted}
	if c.reconcile == nil || !intent.valid() {
		return result, nil
	}
	if err := ctx.Err(); err != nil {
		return result, err
	}
	settled, err := c.reconcile(ctx, intent)
	if err != nil {
		return result, err
	}
	if settled {
		result.Reason, result.Settled = "terminal_fact_reconciled", true
	}
	// Never move to the next candidate from this pass after settlement.
	return result, nil
}

func (c automaticMergeController) selectVerified(ctx context.Context, scope mergePassScope, started time.Time) (automaticMergeSnapshot, automaticMergeSelected, string, error) {
	var empty automaticMergeSelected
	// Refuse a new reservation if any live capability is absent; still
	// allow the caller to reconcile a pre-existing pending intent.
	if (c.mode != automaticMergeExpectedHeadOnly && c.mode != automaticMergeStrictIntegration) ||
		(c.mode == automaticMergeStrictIntegration && c.fence == nil) ||
		c.observe == nil || c.check == nil || c.ownerScope == nil || c.merge == nil || c.reconcile == nil || c.clock == nil || started.IsZero() {
		return automaticMergeSnapshot{}, empty, "automatic_capability_unavailable", nil
	}
	snapshot, err := c.observe(ctx, scope, started)
	if err != nil {
		return snapshot, empty, "", err
	}
	in := &snapshot.Input
	if in.Scope != scope || in.Pending != nil {
		return snapshot, empty, "invalid_observation_scope", nil
	}
	in.StartedAt, in.Now = started, c.clock()
	// Only this trusted controller mode can enable ordinary expected-head
	// admission. Never turn its fresh preview into a claimed atomic fence.
	in.AllowHeadOnly = c.mode == automaticMergeExpectedHeadOnly
	if in.AllowHeadOnly {
		in.BaseFenced = false
	}
	decision := planMergePass(*in)
	if decision.Candidate == nil {
		return snapshot, empty, decision.Reason, nil
	}
	r := *decision.Candidate
	evidence, ok := snapshot.Evidence[r]
	binding, bound := snapshot.Bindings[r]
	if !ok || !bound || !validAutomaticBinding(r, evidence, binding, in.ObservedAt, in.Now) ||
		(c.mode == automaticMergeExpectedHeadOnly && !binding.Grant.AllowExpectedHeadOnly) {
		return snapshot, empty, "owner_or_subject_unverified", nil
	}

	if c.recordedQA != nil && (c.mode != automaticMergeExpectedHeadOnly || !ordinaryRecordedGrantMatches(c.recordedQA, *binding.Grant)) {
		return snapshot, empty, "recorded_qa_policy_unverified", nil
	}
	req := MergeRequest{PRID: strconv.Itoa(r.Number), PRURL: binding.Subject.PRURL, ExpectedHeadSHA: r.Head}
	checks := c.check(ctx, req)
	now := c.clock()
	if !validAutomaticCheckSet(checks, binding.Subject, in.ObservedAt, now, c.recordedQA != nil, c.recordedQA != nil && c.recordedQA.InternalReview) {
		return snapshot, empty, "independent_checks_unverified", nil
	}
	owned, err := c.ownerScope(ctx, binding.Subject, *binding.Grant)
	if err != nil || !owned {
		return snapshot, empty, "current_worker_scope_unverified", err
	}
	boundContext := ctx
	if c.mode == automaticMergeStrictIntegration {
		fence, err := c.fence(ctx, r, binding.Subject)
		now = c.clock()
		if err != nil {
			return snapshot, empty, "base_fence_unavailable", err
		}
		if fence.Capability != automaticMergeFenceExactIntegration || fence.Revision != r || fence.Subject != binding.Subject ||
			!automaticContextUsable(fence.BoundContext) || !validAutomaticTime(fence.VerifiedAt, checks.CheckedAt, now) {
			return snapshot, empty, "base_fence_unsupported", nil
		}
		boundContext = fence.BoundContext
	}
	// Ordinary mode revalidates the exact preview and all facts, then uses
	// the existing expected-head-only action. A concurrent external base
	// update between this read and provider mutation remains a residual race.
	// Bind the stored intent to a stable grant revision and the exact trusted
	// evidence identities, not to transient verifier timestamps.
	digest, err := automaticMergeEvidenceDigest(c.mode, evidence, binding, checks)
	if err != nil {
		return snapshot, empty, "invalid_evidence_digest", err
	}
	evidence.Digest = digest
	// The original complete candidate set has already been checked for
	// ambiguity. Only its chosen exact revision may reach reservation.
	for _, candidate := range in.Candidates {
		if candidate.Revision == r {
			in.Candidates = []mergePassCandidate{candidate}
			break
		}
	}
	return snapshot, automaticMergeSelected{revision: r, request: req, subject: binding.Subject, evidence: evidence, boundContext: boundContext}, "", nil
}

// A missing or cancelled secondary provider-bound context is a normal
// admission refusal, not an error returned by the owning caller's context.
func automaticContextUsable(ctx context.Context) bool {
	return ctx != nil && ctx.Err() == nil
}

func validAutomaticTime(value, after, now time.Time) bool {
	return !value.IsZero() && !after.IsZero() && !now.IsZero() && !value.Before(after) && !now.Before(value)
}

func validAutomaticBinding(r mergePassRevision, e mergePassEvidence, b automaticMergeBinding, observedAt, now time.Time) bool {
	s := b.Subject
	g := b.Grant
	return r.valid() && e.ProviderPRID != "" && validPreparedMergeText(e.ProviderPRID) &&
		len(e.Digest) == 64 && validMergePassSHA(e.Digest) &&
		s.Provider == r.Scope.Provider && s.Host == r.Scope.Host && s.TargetBranch == r.Scope.TargetBranch &&
		s.ProviderPRID == e.ProviderPRID && s.Number == r.Number && s.HeadSHA == r.Head && s.BaseSHA == r.Base &&
		validPreparedMergeText(s.Repository) && validPreparedMergeText(s.PRURL) &&
		validMergePassSHA(b.PreviewTree) && len(b.PreviewTree) == len(r.Head) &&
		validAutomaticTime(b.PreviewVerifiedAt, observedAt, now) &&
		g != nil && g.Enabled && validPreparedMergeText(g.OwnerID) && validPreparedMergeText(g.ProjectID) &&
		validPreparedMergeText(g.Revision) && validPreparedMergeText(string(g.WorkerID)) && g.RepositoryID == r.Scope.RepositoryID && g.Subject == s &&
		!g.WorkerCreatedAt.IsZero() && !g.WorkerCreatedAt.After(g.VerifiedAt) &&
		validAutomaticTime(g.VerifiedAt, observedAt, now)
}

// Match the injected owner policy against the fresh grant; only the
// observation timestamps may change between reads.
func ordinaryRecordedGrantMatches(policy *ordinaryStoredQAPolicy, fresh automaticMergeOwnerGrant) bool {
	if policy == nil || !policy.Enabled || !fresh.Enabled || !fresh.AllowExpectedHeadOnly {
		return false
	}
	old := policy.Grant
	return old.Enabled && old.AllowExpectedHeadOnly && old.OwnerID == fresh.OwnerID && old.ProjectID == fresh.ProjectID &&
		old.WorkerID == fresh.WorkerID && old.WorkerCreatedAt.Equal(fresh.WorkerCreatedAt) && old.RepositoryID == fresh.RepositoryID &&
		old.Revision == fresh.Revision && old.Subject == fresh.Subject
}

func validAutomaticCheckSet(set domain.WorkflowCheckSet, subject domain.WorkflowCheckSubject, observedAt, now time.Time, recordedQA, internalReview bool) bool {
	if set.Subject != subject || !validAutomaticTime(set.CheckedAt, observedAt, now) || len(set.Checks) != 3 {
		return false
	}
	seen := map[domain.WorkflowCheckKind]bool{}
	for _, check := range set.Checks {
		if seen[check.Kind] || check.State != domain.WorkflowCheckPass {
			return false
		}
		switch check.Kind {
		case checkSCM:
		case checkReview, checkQA:
			// Strict #911 evidence remains the default. Ordinary stored QA is
			// explicitly labeled and can only pass with its own configured policy.
			if check.Kind == checkQA && (check.Reason == "qa_pass_recorded_operational") != recordedQA ||
				check.Kind == checkReview && (check.Reason == "ao_review_recorded_operational") != internalReview {
				return false
			}
			if len(check.EvidenceIDs) < 2 {
				return false
			}
		default:
			return false
		}
		ids := map[string]bool{}
		for _, id := range check.EvidenceIDs {
			if !validPreparedMergeText(id) || ids[id] {
				return false
			}
			ids[id] = true
		}
		seen[check.Kind] = true
	}
	return len(seen) == 3
}

func automaticMergeEvidenceDigest(mode automaticMergeExecutionMode, e mergePassEvidence, b automaticMergeBinding, checks domain.WorkflowCheckSet) (string, error) {
	if b.Grant == nil {
		return "", errors.New("automatic merge grant unavailable")
	}
	type checkIdentity struct {
		Kind domain.WorkflowCheckKind
		IDs  []string
	}
	var identities []checkIdentity
	for _, check := range checks.Checks {
		ids := append([]string(nil), check.EvidenceIDs...)
		sort.Strings(ids)
		identities = append(identities, checkIdentity{Kind: check.Kind, IDs: ids})
	}
	sort.Slice(identities, func(i, j int) bool { return identities[i].Kind < identities[j].Kind })
	encoded, err := json.Marshal(struct {
		ProviderPRID, SourceDigest, OwnerID, ProjectID, WorkerID, PolicyRevision, RepositoryID, PreviewTree string
		WorkerCreatedAt                                                                                     time.Time
		AllowExpectedHeadOnly                                                                               bool
		Mode                                                                                                automaticMergeExecutionMode
		Subject                                                                                             domain.WorkflowCheckSubject
		Checks                                                                                              []checkIdentity
	}{e.ProviderPRID, e.Digest, b.Grant.OwnerID, b.Grant.ProjectID, string(b.Grant.WorkerID), b.Grant.Revision, b.Grant.RepositoryID, b.PreviewTree, b.Grant.WorkerCreatedAt.UTC(), b.Grant.AllowExpectedHeadOnly, mode, b.Subject, identities})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}
