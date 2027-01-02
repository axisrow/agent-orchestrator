// Package review is the daemon's HTTP-facing code-review service boundary. The
// core orchestration lives in internal/review; this layer is the thin contract
// the API controller depends on and delegates to the engine, so the same engine
// can also back a future in-process CLI trigger.
package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/reqid"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/telemetrymeta"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

// errRunSuperseded marks a run that became terminal before its result arrived.
// SubmitMany treats it as stale input so it cannot strand valid sibling results
// in the same reviewer submission.
var errRunSuperseded = errors.New("review: run is no longer running")

// ErrInvalid and ErrNotFound re-export the engine sentinels so the HTTP
// controller maps service failures to 422/404 without importing the core.
var (
	ErrInvalid              = reviewcore.ErrInvalid
	ErrNotFound             = reviewcore.ErrNotFound
	ErrConflict             = reviewcore.ErrConflict
	ErrReviewAlreadyRunning = reviewcore.ErrReviewAlreadyRunning
	ErrStalledRunChanged    = reviewcore.ErrStalledRunChanged
	ErrHeadAlreadyReviewed  = reviewcore.ErrHeadAlreadyReviewed
	ErrPROwnedElsewhere     = reviewcore.ErrPROwnedElsewhere
	ErrAgentBinaryNotFound  = ports.ErrAgentBinaryNotFound
	ErrReviewerLimitReached = reviewcore.ErrReviewerLimitReached
)

// reviewErrorKind reduces a trigger failure to a safe category. Raw error text
// can carry repository paths and agent binary locations, so only the kind and a
// stable code ever leave the process.
func reviewErrorKind(err error) string {
	// The engine returns its own sentinels (reviewcore.ErrInvalid / ErrNotFound)
	// and ports.ErrAgentBinaryNotFound, wrapped with %w. Those are mapped to API
	// error kinds only at the HTTP controller boundary, after Trigger has already
	// returned here, so telemetrymeta.ErrorKindAndCode (which only classifies
	// *apierr.Error) would collapse every trigger failure to "internal" and the
	// field could never say why a trigger failed. Classify the sentinels first.
	switch {
	case errors.Is(err, reviewcore.ErrInvalid):
		return "invalid"
	case errors.Is(err, reviewcore.ErrNotFound):
		return "not_found"
	case errors.Is(err, reviewcore.ErrConflict):
		return "conflict"
	case errors.Is(err, ports.ErrAgentBinaryNotFound):
		return "agent_unavailable"
	}
	kind, _ := telemetrymeta.ErrorKindAndCode(err)
	return kind
}

// Manager is the reviews surface the HTTP controller depends on.
type Manager interface {
	RecoverChatReviewers(ctx context.Context) error
	SweepDaemonRestartOrphans(ctx context.Context) error
	ReconcileStalledReviewerTurns(ctx context.Context) error
	TriggerRequested(ctx context.Context, workerID domain.SessionID, req TriggerRequest) (TriggerOutcome, error)
	RequestRereview(ctx context.Context, workerID domain.SessionID, prURL, reviewer string) error
	ResolveReviewComment(ctx context.Context, workerID domain.SessionID, prURL, commentURL string) error
	TriggerAuto(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness) (reviewcore.TriggerResult, error)
	Cancel(ctx context.Context, workerID domain.SessionID) (reviewcore.CancelResult, error)
	TerminateReviewer(ctx context.Context, workerID domain.SessionID, body string) error
	ArchiveReviewer(ctx context.Context, workerID domain.SessionID) error
	TeardownReviewerTerminal(ctx context.Context, workerID domain.SessionID) error
	RestoreReviewer(ctx context.Context, workerID domain.SessionID) (bool, error)
	SwitchReviewer(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness, config domain.AgentConfig) (reviewcore.SessionReviews, error)
	ApplyReviewActivitySignal(ctx context.Context, reviewSessionID string, signal ActivitySignal) error
	Submit(ctx context.Context, workerID domain.SessionID, runID string, verdict domain.ReviewVerdict, body string, findings []domain.ReviewFinding) (domain.ReviewRun, error)
	SubmitMany(ctx context.Context, workerID domain.SessionID, reviews []SubmittedReview) ([]domain.ReviewRun, error)
	// RetryPublication recovers a completed run's provider publication from its
	// saved result without rerunning the review (issue #402).
	RetryPublication(ctx context.Context, workerID domain.SessionID, runID string) (domain.ReviewRun, error)
	// RecoverUncertainPublications is the daemon-startup pass of the bounded
	// automatic recovery (fork issue #407): it reconciles — and retries within
	// a persisted budget — the publications whose outcome was left unknown.
	RecoverUncertainPublications(ctx context.Context) error
	// RedeliverUndeliveredReviewRuns is the daemon-startup pass of the
	// undelivered-verdict retry (fork issue #539): it delivers every terminal
	// verdict its worker still has not received, approve included.
	RedeliverUndeliveredReviewRuns(ctx context.Context) error
	List(ctx context.Context, workerID domain.SessionID) (reviewcore.SessionReviews, error)
	// SendMessageToReviewer types a free-form message into the terminal reviewer
	// pane named by ref (the reviewerHandleId from `ao review ls --json`). It is
	// the delivery path behind `ao send --session <reviewer-handle>`.
	SendMessageToReviewer(ctx context.Context, ref, message string) error
}

// Reducer is the lifecycle reaction boundary used after a review result has
// been persisted.
type Reducer interface {
	ApplyReviewBatch(ctx context.Context, workerID domain.SessionID, batchID string, results []lifecycle.ReviewResult) (lifecycle.ReviewDeliveryOutcome, error)
}

// Service is the API-facing review service. It delegates to the core engine.
type Service struct {
	independent *botBinding
	standalone  *standaloneQueue
	engine      *reviewcore.Engine
	store       Store
	// publishMu serializes provider publication attempts so concurrent or
	// repeated identical submissions observe each other's outcome instead of
	// creating duplicate reviews.
	publishMu          sync.Mutex
	requester          ports.SCMReviewRequester
	resolver           ports.SCMReviewResolver
	publisher          ports.SCMReviewPublisher
	lifecycle          Reducer
	clock              func() time.Time
	telemetry          ports.EventSink
	codexOperationGate ports.CodexOperationGate
	notifications      reviewNotificationSink
	prRefresher        PRRefresher
	// publicationRetryDelay is the backoff before an automatic publication
	// recovery pass; defaulted in New, shortened only by tests.
	publicationRetryDelay time.Duration
	// deliveryRetryDelay is the interval between passes of the
	// undelivered-verdict retry (fork issue #539); defaulted in New, shortened
	// only by tests.
	deliveryRetryDelay time.Duration
	// deliveryRetryMu guards the single self-arming retry timer: arming from a
	// submission and from a retry pass must not stack passes.
	deliveryRetryMu    sync.Mutex
	deliveryRetryTimer *time.Timer
	// engineTrigger indirects the engine's source-tagged trigger so the
	// instrumented path can be exercised without standing up a full engine and
	// its eighteen-method store. Defaulted in New; only tests replace it.
	engineTrigger func(context.Context, domain.SessionID, reviewcore.TriggerOptions) (reviewcore.TriggerResult, error)
}

type reviewNotificationSink interface {
	Notify(context.Context, ports.NotificationIntent) error
}

var _ Manager = (*Service)(nil)

// RecoverChatReviewers restores durable reviewer-owned Chat controllers after
// daemon startup. It is intentionally part of the required manager contract so
// startup wiring cannot silently omit it.
func (s *Service) RecoverChatReviewers(ctx context.Context) error {
	return s.engine.RecoverChatReviewers(ctx)
}

// SweepDaemonRestartOrphans fails running review runs whose reviewer carrier
// died while no daemon was watching. Like RecoverChatReviewers, it is part of
// the required manager contract so startup wiring cannot silently omit it.
func (s *Service) SweepDaemonRestartOrphans(ctx context.Context) error {
	return s.engine.SweepDaemonRestartOrphans(ctx)
}

// ReconcileStalledReviewerTurns ends running review passes whose reviewer turn
// has verifiably stopped — a quota-blocked or idle pane past its grace, or a
// pass past the run time budget — without touching any pane.
func (s *Service) ReconcileStalledReviewerTurns(ctx context.Context) error {
	return s.engine.ReconcileStalledReviewerTurns(ctx)
}

// Store is the review_run persistence surface owned by the service submit path.
type Store interface {
	GetReviewByID(ctx context.Context, id string) (domain.Review, bool, error)
	StartReviewRun(context.Context, string, string, domain.SessionID, string) (bool, error)
	UpdateReviewActivity(ctx context.Context, id string, state domain.ActivityState, agentSessionID, launchID string) (bool, error)
	GetReviewRun(ctx context.Context, id string) (domain.ReviewRun, bool, error)
	GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error)
	SetSessionAutoInjectReview(ctx context.Context, id domain.SessionID, autoInject bool, updatedAt time.Time) (bool, error)
	UpdateReviewRunResult(ctx context.Context, id string, status domain.ReviewRunStatus, verdict domain.ReviewVerdict, body, findingsJSON, githubReviewID string, autoInjectReview bool) (bool, error)
	UpdateReviewRunPublication(ctx context.Context, id string, state domain.ReviewRunPublishState, githubReviewID, githubReviewState, publishError string) (bool, error)
	// IncrementReviewRunPublishAttempts charges one provider POST to the run's
	// persisted automatic-recovery budget and returns the new count (fork
	// issue #407).
	IncrementReviewRunPublishAttempts(ctx context.Context, id string) (int, error)
	// ListReviewRunsForPublicationRecovery returns the completed runs whose
	// publication outcome is unknown — the work list of the automatic recovery
	// pass. Runs past their POST budget stay listed for reconciliation and
	// reason-refresh; the budget gate denies the POST.
	ListReviewRunsForPublicationRecovery(ctx context.Context) ([]domain.ReviewRun, error)
	// ListReviewRunsForDelivery returns the completed runs whose verdict no
	// worker nudge has reached yet — the work list of the retry pass for
	// undelivered terminal verdicts (fork issue #539).
	ListReviewRunsForDelivery(ctx context.Context) ([]domain.ReviewRun, error)
	MarkReviewRunDelivered(ctx context.Context, id string, deliveredAt time.Time) (bool, error)
	ListPRsBySession(ctx context.Context, id domain.SessionID) ([]domain.PullRequest, error)
	ListPRReviews(ctx context.Context, prURL string) ([]domain.PullRequestReview, error)
	ListPRComments(ctx context.Context, prURL string) ([]domain.PullRequestComment, error)
	MarkPRCommentResolved(ctx context.Context, prURL, commentID string) (bool, error)
}

// PRRefresher fetches one pull request fresh from its provider and records it
// on the worker session. It attaches a PR the session does not track yet, but
// never takes one over from another active session.
type PRRefresher interface {
	RefreshPR(ctx context.Context, workerID domain.SessionID, prURL string) error
}

// BranchPRFinder finds open PRs from the worker's own branch that AO does not
// track yet, so a review requested right after opening a PR can attach it
// instead of failing until the SCM observer's next poll.
type BranchPRFinder interface {
	FindBranchPRs(ctx context.Context, workerID domain.SessionID) (BranchPRs, error)
}

// BranchPRs are the open PR URLs a branch lookup found, split by who opened
// them.
type BranchPRs struct {
	// Own are the PRs opened by the account AO is signed in with.
	Own []string
	// OtherAuthor are the PRs another account opened on the same branch; they
	// are attached only when named with --pr.
	OtherAuthor []string
}

// prRefreshTimeout bounds the provider fetch a trigger waits for before
// falling back to the PR facts AO already has.
const prRefreshTimeout = 10 * time.Second

// Option customizes the review service.
type Option func(*Service)

// WithPRRefresher refreshes a worker's PRs from the provider before a
// requested review, so the pass covers the commit actually on the PR.
func WithPRRefresher(r PRRefresher) Option {
	return func(s *Service) { s.prRefresher = r }
}

// WithPublicationRetryDelay overrides the automatic recovery backoff for tests.
func WithPublicationRetryDelay(d time.Duration) Option {
	return func(s *Service) { s.publicationRetryDelay = d }
}

// WithDeliveryRetryDelay overrides the undelivered-verdict retry interval for
// tests.
func WithDeliveryRetryDelay(d time.Duration) Option {
	return func(s *Service) { s.deliveryRetryDelay = d }
}

// WithClock overrides the service clock for tests.
func WithClock(clock func() time.Time) Option {
	return func(s *Service) { s.clock = clock }
}

// WithReviewRequester wires provider-backed re-review requests.
func WithReviewRequester(requester ports.SCMReviewRequester) Option {
	return func(s *Service) { s.requester = requester }
}

// WithReviewResolver wires provider-backed review-thread resolution.
func WithReviewResolver(resolver ports.SCMReviewResolver) Option {
	return func(s *Service) { s.resolver = resolver }
}

// WithReviewPublisher wires daemon-owned provider publication of submitted
// reviews. Unwired (tests), submissions record results without publishing.
func WithReviewPublisher(publisher ports.SCMReviewPublisher) Option {
	return func(s *Service) { s.publisher = publisher }
}

// WithLifecycleReducer wires post-submit review delivery through lifecycle.
func WithLifecycleReducer(r Reducer) Option {
	return func(s *Service) { s.lifecycle = r }
}

// WithTelemetry records review outcomes.
//
// Code review is a headline feature with no telemetry at all, so there is no way
// to answer whether reviewers are used, whether they approve or request changes,
// or how long a pass takes. Optional so the service still works unwired, which
// is how every existing test constructs it.
func WithTelemetry(sink ports.EventSink) Option {
	return func(s *Service) { s.telemetry = sink }
}

// WithNotificationSink publishes durable review results after their run has
// reached complete. The run id is the dedupe key, so submit retries are safe.
func WithNotificationSink(sink reviewNotificationSink) Option {
	return func(s *Service) { s.notifications = sink }
}

// WithCodexAccountOperationGate prevents new Codex reviewer controllers from
// entering while the device-global Codex credential is changing.
func WithCodexAccountOperationGate(gate ports.CodexOperationGate) Option {
	return func(s *Service) { s.codexOperationGate = gate }
}

// emit reports an event when a sink is wired.
//
// Only enum-like fields are ever passed in. Never the review body, the PR URL,
// or the target SHA: the body is reviewer prose about someone's code, and the URL
// and SHA identify the repository. The daemon's remote allowlist would drop
// unknown keys anyway, but the intent belongs at the call site.
func (s *Service) emit(ctx context.Context, name string, sessionID domain.SessionID, payload map[string]any) {
	if s.telemetry == nil {
		return
	}
	session := sessionID
	s.telemetry.Emit(context.Background(), ports.TelemetryEvent{
		Name:       name,
		Source:     "review_service",
		OccurredAt: s.clock(),
		Level:      ports.TelemetryLevelInfo,
		SessionID:  &session,
		RequestID:  reqid.FromContext(ctx),
		Payload:    payload,
	})
}

// New wraps a core review engine as the API-facing service.
func New(engine *reviewcore.Engine, store Store, opts ...Option) *Service {
	s := &Service{
		engine:                engine,
		store:                 store,
		clock:                 func() time.Time { return time.Now().UTC() },
		publicationRetryDelay: autoPublicationRetryDelay,
		deliveryRetryDelay:    deliveryRetryDelay,
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.engineTrigger == nil {
		s.engineTrigger = func(ctx context.Context, workerID domain.SessionID, opts reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
			return s.engine.TriggerWithOptions(ctx, workerID, opts)
		}
	}
	return s
}

// RequestRereview asks the SCM provider to request another review from reviewer
// on one of the worker session's tracked PRs.
func (s *Service) RequestRereview(ctx context.Context, workerID domain.SessionID, prURL, reviewer string) error {
	reviewer = strings.TrimSpace(strings.TrimPrefix(reviewer, "@"))
	if workerID == "" {
		return fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if reviewer == "" {
		return fmt.Errorf("%w: reviewer is required", ErrInvalid)
	}
	if s.requester == nil {
		return fmt.Errorf("%w: review request provider is unavailable", ErrInvalid)
	}
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return err
	}
	if len(prs) == 0 {
		return fmt.Errorf("%w: worker %q has no PR", ErrInvalid, workerID)
	}
	pr, ok := selectRereviewPR(prs, prURL)
	if !ok {
		return fmt.Errorf("%w: pull request is not tracked for worker %q", ErrNotFound, workerID)
	}
	if pr.Closed || pr.Merged {
		return fmt.Errorf("%w: pull request is not open", ErrInvalid)
	}
	if !reviewerReviewedPR(ctx, s.store, pr.URL, reviewer) {
		return fmt.Errorf("%w: reviewer %q has not reviewed this PR", ErrInvalid, reviewer)
	}
	ref, err := reviewRequestRef(pr)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := s.requester.RequestReview(ctx, ports.SCMReviewRequest{PR: ref, Reviewer: reviewer}); err != nil {
		if errors.Is(err, ports.ErrSCMNotFound) {
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		if errors.Is(err, ports.ErrSCMUnsupported) {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return err
	}
	s.emit(ctx, "ao.review.rereview_requested", workerID, map[string]any{
		"provider": pr.Provider,
	})
	return nil
}

func selectRereviewPR(prs []domain.PullRequest, prURL string) (domain.PullRequest, bool) {
	want := strings.TrimSpace(prURL)
	if want == "" && len(prs) == 1 {
		return prs[0], true
	}
	for _, pr := range prs {
		if pr.URL == want || pr.HTMLURL == want {
			return pr, true
		}
	}
	return domain.PullRequest{}, false
}

func reviewerReviewedPR(ctx context.Context, store Store, prURL, reviewer string) bool {
	reviews, err := store.ListPRReviews(ctx, prURL)
	if err != nil {
		return false
	}
	for _, review := range reviews {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(review.Author), "@"), reviewer) {
			return true
		}
	}
	comments, err := store.ListPRComments(ctx, prURL)
	if err != nil {
		return false
	}
	for _, comment := range comments {
		if strings.EqualFold(strings.TrimPrefix(strings.TrimSpace(comment.Author), "@"), reviewer) {
			return true
		}
	}
	return false
}

func reviewRequestRef(pr domain.PullRequest) (ports.SCMPRRef, error) {
	repo := ports.SCMRepo{Provider: pr.Provider, Host: pr.Host, Repo: pr.Repo}
	if repo.Provider == "" {
		repo.Provider = providerFromPRURL(pr.URL)
	}
	if repo.Host == "" {
		repo.Host = hostFromPRURL(pr.URL)
	}
	if repo.Repo != "" {
		parts := strings.SplitN(repo.Repo, "/", 2)
		if len(parts) == 2 {
			repo.Owner = parts[0]
			repo.Name = parts[1]
		}
	}
	if repo.Provider == "github" && (repo.Owner == "" || repo.Name == "") {
		owner, name := githubOwnerRepoFromPRURL(pr.URL)
		repo.Owner, repo.Name = owner, name
		if repo.Repo == "" && owner != "" && name != "" {
			repo.Repo = owner + "/" + name
		}
	}
	if pr.Number <= 0 || repo.Provider == "" || repo.Owner == "" || repo.Name == "" {
		return ports.SCMPRRef{}, fmt.Errorf("invalid pull request reference")
	}
	return ports.SCMPRRef{Repo: repo, Number: pr.Number, URL: pr.URL}, nil
}

func providerFromPRURL(raw string) string {
	if strings.Contains(raw, "/-/merge_requests/") {
		return "gitlab"
	}
	if strings.Contains(raw, "/pull/") {
		return "github"
	}
	return ""
}

func hostFromPRURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

func githubOwnerRepoFromPRURL(raw string) (string, string) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) >= 4 && parts[2] == "pull" {
		return parts[0], parts[1]
	}
	return "", ""
}

// ResolveReviewComment resolves the provider review thread that owns the given
// unresolved review comment.
func (s *Service) ResolveReviewComment(ctx context.Context, workerID domain.SessionID, prURL, commentURL string) error {
	commentURL = strings.TrimSpace(commentURL)
	if workerID == "" {
		return fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if commentURL == "" {
		return fmt.Errorf("%w: comment URL is required", ErrInvalid)
	}
	if s.resolver == nil {
		return fmt.Errorf("%w: review resolver provider is unavailable", ErrInvalid)
	}
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return err
	}
	pr, ok := selectRereviewPR(prs, prURL)
	if !ok {
		return fmt.Errorf("%w: pull request is not tracked for worker %q", ErrNotFound, workerID)
	}
	comments, err := s.store.ListPRComments(ctx, pr.URL)
	if err != nil {
		return err
	}
	var target domain.PullRequestComment
	for _, comment := range comments {
		if comment.URL == commentURL {
			target = comment
			break
		}
	}
	if target.ThreadID == "" {
		return fmt.Errorf("%w: review comment is not tracked for this PR", ErrNotFound)
	}
	if target.Resolved {
		return nil
	}
	ref, err := reviewRequestRef(pr)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	if err := s.resolver.ResolveReviewThread(ctx, ports.SCMReviewResolveRequest{PR: ref, ThreadID: target.ThreadID}); err != nil {
		if errors.Is(err, ports.ErrSCMNotFound) {
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		}
		if errors.Is(err, ports.ErrSCMUnsupported) {
			return fmt.Errorf("%w: %w", ErrInvalid, err)
		}
		return err
	}
	if updated, err := s.store.MarkPRCommentResolved(ctx, pr.URL, target.ID); err != nil {
		return err
	} else if !updated {
		return fmt.Errorf("%w: review comment is not tracked for this PR", ErrNotFound)
	}
	s.emit(ctx, "ao.review.comment_resolved", workerID, map[string]any{"provider": pr.Provider})
	return nil
}

// TriggerRequest is a client-requested review pass with its same-commit and
// feedback policy.
type TriggerRequest struct {
	Harness domain.ReviewerHarness
	Config  domain.AgentConfig
	// Source is manual (a person) or agent (an AO session through the CLI).
	// Automatic passes come only from the daemon through TriggerAuto.
	Source        domain.ReviewTriggerSource
	InterfaceMode domain.ReviewerInterfaceMode
	// PRURL restricts the pass to one PR, attaching it to the worker first when
	// AO does not track it yet.
	PRURL              string
	RejectReviewedHead bool
	StalledRunID       string
	Rerun              bool
	// EnableAutoInject turns on the worker session's review auto-inject once a
	// pass has started, so the reviewer's PR review comments reach the worker.
	EnableAutoInject bool
}

// TriggerOutcome is the trigger result plus whether this request turned the
// session's review auto-inject on.
type TriggerOutcome struct {
	reviewcore.TriggerResult
	AutoInjectEnabled bool
}

// TriggerRequested starts a client-requested review pass.
func (s *Service) TriggerRequested(ctx context.Context, workerID domain.SessionID, req TriggerRequest) (TriggerOutcome, error) {
	source := req.Source
	if source == "" {
		source = domain.ReviewTriggerManual
	}
	if source != domain.ReviewTriggerManual && source != domain.ReviewTriggerAgent {
		return TriggerOutcome{}, fmt.Errorf("%w: review trigger source must be %q or %q", ErrInvalid, domain.ReviewTriggerManual, domain.ReviewTriggerAgent)
	}
	if mode := req.InterfaceMode; mode != "" && mode != domain.ReviewerInterfaceChat && mode != domain.ReviewerInterfaceTUI {
		return TriggerOutcome{}, fmt.Errorf("%w: unknown reviewer interface mode %q", ErrInvalid, mode)
	}
	if req.Rerun && req.RejectReviewedHead {
		return TriggerOutcome{}, fmt.Errorf("%w: rerun cannot be combined with rejecting an already-reviewed head", ErrInvalid)
	}
	branchLookupFoundNone, err := s.refreshPRs(ctx, workerID, strings.TrimSpace(req.PRURL))
	if err != nil {
		return TriggerOutcome{}, err
	}
	result, err := s.triggerWithOptions(ctx, workerID, reviewcore.TriggerOptions{
		Harness:                 req.Harness,
		Config:                  req.Config,
		Source:                  source,
		InterfaceMode:           req.InterfaceMode,
		PRURL:                   strings.TrimSpace(req.PRURL),
		RejectReviewedHead:      req.RejectReviewedHead,
		StalledRunID:            req.StalledRunID,
		Rerun:                   req.Rerun,
		BranchPRLookupFoundNone: branchLookupFoundNone,
	})
	if err != nil {
		return TriggerOutcome{}, err
	}
	outcome := TriggerOutcome{TriggerResult: result}
	if !req.EnableAutoInject {
		return outcome, nil
	}
	// Only after a pass exists: a rejected or failed trigger must not change
	// the session's feedback policy. Delivery reads the session's live setting
	// when the result arrives, so turning it on now covers this pass.
	session, ok, err := s.store.GetSession(ctx, workerID)
	if err != nil {
		return TriggerOutcome{}, err
	}
	if !ok {
		return TriggerOutcome{}, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
	}
	if session.AutoInjectReview {
		return outcome, nil
	}
	updated, err := s.store.SetSessionAutoInjectReview(ctx, workerID, true, s.clock())
	if err != nil {
		return TriggerOutcome{}, fmt.Errorf("enable review auto-inject: %w", err)
	}
	outcome.AutoInjectEnabled = updated
	return outcome, nil
}

// refreshPRs fetches the worker's PRs fresh from the provider before a
// requested review, so the pass reviews the commit really on the PR rather than
// whatever the SCM observer last saw. A named PR is attached first when AO does
// not track it yet; failing to fetch it is an error, because there is nothing
// else to review. Refreshing already-tracked PRs is best effort: on failure the
// trigger proceeds with the facts AO has, and its same-commit checks still
// report a push AO has not observed. It reports whether a lookup of the
// worker's branch ran and found no open PR.
func (s *Service) refreshPRs(ctx context.Context, workerID domain.SessionID, prURL string) (bool, error) {
	if s.prRefresher == nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, prRefreshTimeout)
	defer cancel()
	tracked, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return false, err
	}
	if prURL == "" && !hasOpenPR(tracked) {
		return s.attachBranchPR(ctx, workerID)
	}
	if prURL != "" {
		known := false
		for _, pr := range tracked {
			if pr.URL == prURL || pr.HTMLURL == prURL {
				known = true
				break
			}
		}
		if err := s.prRefresher.RefreshPR(ctx, workerID, prURL); err != nil && !known {
			return false, err
		} else if err != nil {
			slog.Default().WarnContext(ctx, "review trigger: refresh named PR failed; using stored facts", "session", workerID, "err", err)
		}
		return false, nil
	}
	for _, pr := range tracked {
		if pr.Merged || pr.Closed {
			continue
		}
		if err := s.prRefresher.RefreshPR(ctx, workerID, firstNonEmpty(pr.HTMLURL, pr.URL)); err != nil {
			slog.Default().WarnContext(ctx, "review trigger: refresh PR failed; using stored facts", "session", workerID, "err", err)
		}
	}
	return false, nil
}

// hasOpenPR reports whether any tracked PR is still open. A session whose
// only tracked PRs are closed or merged may have opened a new one on the same
// branch.
func hasOpenPR(prs []domain.PullRequest) bool {
	for _, pr := range prs {
		if !pr.Merged && !pr.Closed {
			return true
		}
	}
	return false
}

// attachBranchPR attaches the one open PR from the worker's branch when AO
// tracks no open PR yet, typically because the PR was opened moments ago. Finding
// nothing leaves the engine to report that no PR is tracked, and is reported
// as true so the engine can say the branch has none; a failed lookup, several
// candidates, and a PR another account opened are reported with the exact
// retry command. Another account's PR is never attached without --pr, the
// same rule the SCM observer follows.
func (s *Service) attachBranchPR(ctx context.Context, workerID domain.SessionID) (bool, error) {
	finder, ok := s.prRefresher.(BranchPRFinder)
	if !ok {
		return false, nil
	}
	found, err := finder.FindBranchPRs(ctx, workerID)
	if err != nil {
		// Nothing is tracked, so the review cannot go ahead; say the lookup
		// failed rather than that the branch has no PR.
		slog.Default().WarnContext(ctx, "review trigger: find PR on worker branch failed", "session", workerID, "err", err)
		return false, fmt.Errorf("%w: AO is not tracking an open PR for worker %q yet and could not look up open PRs from its branch (%w); if you just opened one, run `ao review trigger %s --pr <url>` with that PR's URL", ErrInvalid, workerID, err, workerID)
	}
	switch len(found.Own) {
	case 0:
		if len(found.OtherAuthor) > 0 {
			return false, fmt.Errorf("%w: AO is not tracking an open PR for worker %q yet; found a PR from another author on its branch, which AO does not attach automatically; to review it anyway, run %s", ErrInvalid, workerID, retryCommands(workerID, found.OtherAuthor))
		}
		return true, nil
	case 1:
		// The PR may have closed since the lookup, seconds ago; say it was
		// found, so a not-found or not-open error does not read as a miss.
		prURL := found.Own[0]
		if err := s.prRefresher.RefreshPR(ctx, workerID, prURL); err != nil {
			return false, fmt.Errorf("found PR %s on worker %q's branch but could not attach it: %w; run `ao review trigger %s --pr %s` to try again", prURL, workerID, err, workerID, prURL)
		}
		return false, nil
	}
	return false, fmt.Errorf("%w: worker %q has %d open PRs from its branch that AO does not track yet; name one: %s", ErrInvalid, workerID, len(found.Own), retryCommands(workerID, found.Own))
}

// retryCommands lists the `ao review trigger --pr` command for each URL.
func retryCommands(workerID domain.SessionID, urls []string) string {
	cmds := make([]string, len(urls))
	for i, prURL := range urls {
		cmds[i] = fmt.Sprintf("`ao review trigger %s --pr %s`", workerID, prURL)
	}
	return strings.Join(cmds, ", ")
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// TriggerAuto starts a daemon-initiated review pass.
func (s *Service) TriggerAuto(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness) (reviewcore.TriggerResult, error) {
	return s.triggerWithOptions(ctx, workerID, reviewcore.TriggerOptions{Harness: harness, Source: domain.ReviewTriggerAuto})
}

// TriggerAutoObserved reuses the normal automatic review path, scoped to the
// exact verified persisted PR head. The engine rechecks it under its worker lock.
func (s *Service) TriggerAutoObserved(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness, prURL, head string) (reviewcore.TriggerResult, error) {
	if prURL == "" || strings.TrimSpace(prURL) != prURL || !reviewcore.ValidImmutableHead(head) {
		return reviewcore.TriggerResult{SkipReason: "observed_head_unverified"}, nil
	}
	return s.triggerWithOptions(ctx, workerID, reviewcore.TriggerOptions{Harness: harness, Source: domain.ReviewTriggerAuto, PRURL: prURL, ObservedHeadSHA: head})
}

// TriggerAutoPush starts a daemon-initiated review pass for a worker the
// daemon observed pushing. localHeads maps source branch to the pushed remote
// tip so the pass plans against the pushed head without waiting for the SCM
// observer's next poll; the idle gate of the periodic sweep does not apply.
func (s *Service) TriggerAutoPush(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness, localHeads map[string]string) (reviewcore.TriggerResult, error) {
	return s.triggerWithOptions(ctx, workerID, reviewcore.TriggerOptions{Harness: harness, Source: domain.ReviewTriggerAuto, PushTriggered: true, LocalHeads: localHeads})
}

// triggerWithOptions is the single instrumented trigger path. Every entry
// point routes through it so an automatic pass is never invisible: before
// this, only the manual Trigger emitted, which made auto-review
// indistinguishable from manual review in every downstream funnel even though
// the two answer completely different product questions.
func (s *Service) triggerWithOptions(
	ctx context.Context,
	workerID domain.SessionID,
	opts reviewcore.TriggerOptions,
) (reviewcore.TriggerResult, error) {
	harness, config, source := opts.Harness, opts.Config, opts.Source
	triggeredPayload := map[string]any{"trigger": string(source), "rerun": opts.Rerun}
	if err := config.Validate(); err != nil {
		err = fmt.Errorf("%w: reviewer config: %w", ErrInvalid, err)
		s.emit(ctx, "ao.review.trigger_failed", workerID, map[string]any{
			"error_kind": reviewErrorKind(err),
			"trigger":    string(source),
		})
		return reviewcore.TriggerResult{}, err
	}
	usesCodex := s.codexReviewUsesCodex(ctx, workerID, harness)
	var release func()
	if usesCodex && s.codexOperationGate != nil {
		var err error
		release, err = s.codexOperationGate.AcquireSharedWait(ctx)
		if err != nil {
			return reviewcore.TriggerResult{}, err
		}
		defer release()
	}
	result, err := s.engineTrigger(ctx, workerID, opts)
	if err != nil {
		s.emit(ctx, "ao.review.trigger_failed", workerID, map[string]any{
			"error_kind": reviewErrorKind(err),
			"trigger":    string(source),
		})
		return result, err
	}
	if result.Run.Harness != "" {
		triggeredPayload["harness"] = string(result.Run.Harness)
	}
	// A created run or a restarted pass is an actual review. Reused and skipped
	// automatic attempts can recur on every sweep and are not new reviews.
	createdOrRestarted := result.Created || len(result.CreatedRuns) > 0
	if !createdOrRestarted {
		return result, nil
	}
	triggeredPayload["created_runs"] = len(result.CreatedRuns)
	s.emit(ctx, "ao.review.triggered", workerID, triggeredPayload)
	return result, nil
}

// Cancel stops the live reviewer pane and marks running review passes as failed.
func (s *Service) Cancel(ctx context.Context, workerID domain.SessionID) (reviewcore.CancelResult, error) {
	result, err := s.engine.Cancel(ctx, workerID)
	if err != nil {
		return result, err
	}
	s.emit(ctx, "ao.review.cancelled", workerID, map[string]any{
		"cancelled_runs": len(result.CancelledRuns),
	})
	return result, nil
}

// TerminateReviewer hard-destroys the reviewer pane for worker lifecycle
// teardown and marks any running review runs as cancelled.
func (s *Service) TerminateReviewer(ctx context.Context, workerID domain.SessionID, body string) error {
	_, err := s.engine.TerminateReviewer(ctx, workerID, body)
	return err
}

// TeardownReviewerTerminal removes reviewer panes during recovery-oriented
// worker shutdown while preserving review rows and native reviewer session ids.
func (s *Service) TeardownReviewerTerminal(ctx context.Context, workerID domain.SessionID) error {
	return s.engine.TeardownReviewerTerminal(ctx, workerID)
}

// RestoreReviewer relaunches an idle reviewer pane after its worker has been restored.
// It reports whether a pane was actually restored; a worker without review
// history no-ops.
func (s *Service) RestoreReviewer(ctx context.Context, workerID domain.SessionID) (bool, error) {
	release, err := s.acquireReviewerCodexAdmission(ctx, workerID, "")
	if err != nil {
		return false, err
	}
	defer release()
	result, err := s.engine.RestoreReviewer(ctx, workerID)
	return result.Restored, err
}

// SwitchReviewer atomically persists a worker's reviewer preference and returns
// the authoritative post-switch review state.
func (s *Service) SwitchReviewer(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness, config domain.AgentConfig) (reviewcore.SessionReviews, error) {
	release, err := s.acquireReviewerCodexAdmission(ctx, workerID, harness)
	if err != nil {
		return reviewcore.SessionReviews{}, err
	}
	defer release()
	return s.engine.SwitchReviewer(ctx, workerID, harness, config)
}

func (s *Service) codexReviewUsesCodex(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness) bool {
	if harness == domain.ReviewerCodex {
		return true
	}
	if harness != "" {
		return false
	}
	rec, ok, err := s.store.GetSession(ctx, workerID)
	return err == nil && ok && (rec.Harness == domain.HarnessCodex || rec.ReviewerHarness == domain.ReviewerCodex)
}

func (s *Service) acquireReviewerCodexAdmission(ctx context.Context, workerID domain.SessionID, harness domain.ReviewerHarness) (func(), error) {
	if s.codexOperationGate == nil || !s.codexReviewUsesCodex(ctx, workerID, harness) {
		return func() {}, nil
	}
	return s.codexOperationGate.AcquireSharedWait(ctx)
}

// ActivitySignal is reviewer-owned hook metadata.
type ActivitySignal struct {
	RunID          string
	WorkerID       domain.SessionID
	Event          string
	State          domain.ActivityState
	AgentSessionID string
	LaunchID       string
}

// ApplyReviewActivitySignal records reviewer-owned hook facts without touching
// the worker session lifecycle row.
func (s *Service) ApplyReviewActivitySignal(ctx context.Context, reviewSessionID string, signal ActivitySignal) error {
	if reviewSessionID == "" {
		return fmt.Errorf("%w: review session id is required", ErrInvalid)
	}
	review, ok, err := s.store.GetReviewByID(ctx, reviewSessionID)
	if err != nil {
		return err
	} else if !ok {
		return fmt.Errorf("%w: review session %q", ErrNotFound, reviewSessionID)
	}
	if signal.RunID != "" {
		if signal.Event != "review-started" || signal.State != domain.ActivityActive || signal.LaunchID == "" || signal.WorkerID != review.SessionID {
			return fmt.Errorf("%w: invalid review pickup", ErrInvalid)
		}
		ok, err := s.store.StartReviewRun(ctx, signal.RunID, reviewSessionID, signal.WorkerID, signal.LaunchID)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("%w: inactive run or stale reviewer launch", ErrNotFound)
		}
		return nil
	}
	if signal.AgentSessionID == "" && signal.State == "" {
		return nil
	}
	updated, err := s.store.UpdateReviewActivity(ctx, reviewSessionID, signal.State, signal.AgentSessionID, signal.LaunchID)
	if err != nil {
		return err
	}
	if !updated {
		// A live reviewer row is reused across launches. Once it carries a launch
		// generation, a delayed hook from an older reviewer must not clobber the
		// replacement's activity state. Treat that as a successful no-op.
		if review.ReviewerLaunchID != "" && signal.LaunchID != review.ReviewerLaunchID {
			return nil
		}
		return fmt.Errorf("%w: review session %q", ErrNotFound, reviewSessionID)
	}
	return nil
}

// SubmittedReview is one review result supplied by the reviewer CLI.
type SubmittedReview struct {
	RunID          string
	Verdict        domain.ReviewVerdict
	Body           string
	Findings       []domain.ReviewFinding
	GithubReviewID string
}

// Submit records a reviewer's result for a specific worker review pass and
// publishes it to the provider.
func (s *Service) Submit(ctx context.Context, workerID domain.SessionID, runID string, verdict domain.ReviewVerdict, body string, findings []domain.ReviewFinding) (domain.ReviewRun, error) {
	runs, err := s.SubmitMany(ctx, workerID, []SubmittedReview{{
		RunID:    runID,
		Verdict:  verdict,
		Body:     body,
		Findings: findings,
	}})
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if len(runs) == 0 {
		return domain.ReviewRun{}, fmt.Errorf("%w: no review result submitted", ErrInvalid)
	}
	return runs[0], nil
}

// SubmitMany records one reviewer CLI submission containing results for one or
// more PR-scoped runs, publishes each result to the provider, and delivers
// worker feedback. Delivery is scoped to the runs in this submission, so a
// missing/stuck result for another PR in the same trigger cannot block
// feedback.
func (s *Service) SubmitMany(ctx context.Context, workerID domain.SessionID, reviews []SubmittedReview) ([]domain.ReviewRun, error) {
	if workerID == "" {
		return nil, fmt.Errorf("%w: worker session id is required", ErrInvalid)
	}
	if len(reviews) == 0 {
		return nil, fmt.Errorf("%w: at least one review result is required", ErrInvalid)
	}
	if s.store == nil {
		return nil, fmt.Errorf("review service store is not configured")
	}
	runs := make([]submittedRun, 0, len(reviews))
	var supersededRunIDs []string
	for _, review := range reviews {
		run, fresh, err := s.submitOne(ctx, workerID, review)
		if err != nil {
			// A newer trigger or lifecycle cancellation may have made one queued
			// run terminal while the reviewer was working. That run is no longer
			// submittable, but it must not prevent valid siblings from delivery.
			if errors.Is(err, errRunSuperseded) {
				supersededRunIDs = append(supersededRunIDs, review.RunID)
				continue
			}
			return nil, err
		}
		runs = append(runs, submittedRun{run: run, fresh: fresh})
	}
	if len(runs) == 0 {
		if len(supersededRunIDs) > 0 {
			return nil, fmt.Errorf("%w: no submittable review runs in submission (superseded: %s)", ErrInvalid, strings.Join(supersededRunIDs, ", "))
		}
		return nil, fmt.Errorf("%w: no submittable review runs in submission", ErrInvalid)
	}
	s.publishSubmitted(ctx, workerID, runs)
	for _, submitted := range runs {
		if !submitted.fresh {
			continue
		}
		run := submitted.run
		s.emit(ctx, "ao.review.submitted", workerID, map[string]any{
			"harness":     string(run.Harness),
			"verdict":     string(run.Verdict),
			"duration_ms": s.clock().Sub(run.CreatedAt).Milliseconds(),
			// Publication outcome, now owned by the daemon: whether the provider
			// accepted the review for this pass.
			"posted_to_provider": run.PublishState == domain.ReviewPublishPublished,
			"trigger":            string(run.TriggerSource),
			// A size, never the text. Review depth is otherwise unobservable: a
			// changes-requested verdict with a two-line body and one with a full
			// findings list are the same event without it.
			"body_bytes": len(run.Body),
			// Whether the session policy will let this result reach the worker at
			// all, recorded at the moment it is snapshotted onto the run.
			"auto_inject": run.AutoInjectReview,
		})
	}
	delivered := make([]domain.ReviewRun, 0, len(runs))
	for _, submitted := range runs {
		delivered = append(delivered, submitted.run)
	}
	// Publication has settled by here, so any reviewer pane whose last pass
	// ended with this submission can be reaped now (fork issue #364): an idle
	// TUI pane has no sessions row and would otherwise linger — and read as an
	// orphaned process tree — long after its work was published.
	if s.engine != nil {
		s.engine.ReapCompletedReviewers(ctx, workerID, delivered)
	}
	if s.lifecycle == nil {
		return delivered, nil
	}
	delivered, err := s.deliverSubmitted(ctx, workerID, delivered)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]domain.ReviewRun, len(delivered))
	for _, run := range delivered {
		byID[run.ID] = run
	}
	for i := range runs {
		if deliveredRun, ok := byID[runs[i].run.ID]; ok {
			runs[i].run = deliveredRun
		}
	}
	out := make([]domain.ReviewRun, 0, len(runs))
	for _, submitted := range runs {
		out = append(out, submitted.run)
	}
	return out, nil
}

// submittedRun pairs a recorded run with whether this submission performed the
// running → complete transition. Telemetry fires only for fresh transitions;
// re-submitting an already-recorded run stays a silent idempotent replay.
type submittedRun struct {
	run   domain.ReviewRun
	fresh bool
}

func (s *Service) submitOne(ctx context.Context, workerID domain.SessionID, review SubmittedReview) (domain.ReviewRun, bool, error) {
	runID := review.RunID
	verdict := review.Verdict
	body := review.Body
	findings := review.Findings
	if runID == "" {
		return domain.ReviewRun{}, false, fmt.Errorf("%w: review run id is required", ErrInvalid)
	}
	if err := validateVerdict(verdict, body, findings); err != nil {
		return domain.ReviewRun{}, false, err
	}
	findingsJSON, err := json.Marshal(findings)
	if err != nil {
		return domain.ReviewRun{}, false, fmt.Errorf("encode review findings: %w", err)
	}
	if findings == nil {
		findingsJSON = []byte("[]")
	}
	run, ok, err := s.store.GetReviewRun(ctx, runID)
	if err != nil {
		return domain.ReviewRun{}, false, err
	}
	if !ok {
		return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q", ErrNotFound, runID)
	}
	if run.SessionID != workerID {
		return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q does not belong to worker %q", ErrInvalid, runID, workerID)
	}

	fresh := false
	// One re-read after a lost transition: concurrent identical submissions of
	// one run race this CAS, and the loser must fall through to the same
	// idempotent acceptance a late reader gets — not report the run superseded.
classifyRun:
	for retry := 0; ; retry++ {
		switch run.Status {
		case domain.ReviewRunRunning:
			session, found, err := s.store.GetSession(ctx, workerID)
			if err != nil {
				return domain.ReviewRun{}, false, err
			}
			if !found {
				return domain.ReviewRun{}, false, fmt.Errorf("%w: worker session %q", ErrNotFound, workerID)
			}
			// A fresh result must carry something publishable: GitHub rejects a
			// review with an empty body and no comments.
			if body == "" && len(findings) == 0 {
				return domain.ReviewRun{}, false, fmt.Errorf("%w: a review requires a body or at least one inline finding", ErrInvalid)
			}
			updated, err := s.store.UpdateReviewRunResult(ctx, run.ID, domain.ReviewRunComplete, verdict, body, string(findingsJSON), "", session.AutoInjectReview)
			if err != nil {
				return domain.ReviewRun{}, false, err
			}
			if !updated {
				if retry > 0 {
					return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q is not running", errRunSuperseded, runID)
				}
				reread, ok, err := s.store.GetReviewRun(ctx, runID)
				if err != nil {
					return domain.ReviewRun{}, false, err
				}
				if !ok {
					return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q", ErrNotFound, runID)
				}
				run = reread
				continue classifyRun
			}
			run.Status = domain.ReviewRunComplete
			run.Verdict = verdict
			run.Body = body
			run.Findings = findings
			run.GithubReviewID = ""
			run.GithubReviewState = ""
			run.AutoInjectReview = session.AutoInjectReview
			fresh = true
		case domain.ReviewRunComplete:
			if run.Verdict != verdict {
				return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q already recorded verdict %q", ErrInvalid, runID, run.Verdict)
			}
			if body != "" && body != run.Body {
				return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q already recorded a different body", ErrInvalid, runID)
			}
			if !findingsEqual(run.Findings, findings) {
				return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q already recorded different inline findings", ErrInvalid, runID)
			}
		case domain.ReviewRunDelivered:
			if run.Verdict != verdict {
				return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q already recorded verdict %q", ErrInvalid, runID, run.Verdict)
			}
			if body != "" && body != run.Body {
				return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q already recorded a different body", ErrInvalid, runID)
			}
			if !findingsEqual(run.Findings, findings) {
				return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q already recorded different inline findings", ErrInvalid, runID)
			}
		default:
			return domain.ReviewRun{}, false, fmt.Errorf("%w: review run %q is not running", errRunSuperseded, runID)
		}
		break
	}
	s.emitReviewNotification(ctx, run)
	return run, fresh, nil
}

func findingsEqual(a, b []domain.ReviewFinding) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// publishSubmitted publishes every recorded result to the provider, once per
// run, and records the returned review id. The publish mutex serializes
// attempts so concurrent identical submissions cannot create duplicate
// reviews: the loser observes the winner's published state and returns it.
func (s *Service) publishSubmitted(ctx context.Context, workerID domain.SessionID, runs []submittedRun) {
	if s.publisher == nil {
		return
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	for i := range runs {
		if s.publishOne(ctx, workerID, &runs[i].run, publishSubmit, "") {
			s.schedulePublicationRecovery(ctx, workerID, &runs[i].run)
		}
	}
}

// RetryPublication is the publish-only recovery path for a completed run
// (issue #402): the operator asks AO to finish — or reconcile — a publication
// whose outcome was lost, without launching another reviewer or recomputing
// the verdict. The run's saved result, reviewed SHA, findings, and publication
// marker are reused verbatim. The publish mutex serializes retries with each
// other and with submit-time publication, so concurrent retries of one run
// cannot duplicate the review; a run already holding a provider review id is
// returned untouched.
func (s *Service) RetryPublication(ctx context.Context, workerID domain.SessionID, runID string) (domain.ReviewRun, error) {
	if s.publisher == nil {
		return domain.ReviewRun{}, fmt.Errorf("%w: review publication provider is unavailable", ErrInvalid)
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	run, ok, err := s.store.GetReviewRun(ctx, runID)
	if err != nil {
		return domain.ReviewRun{}, err
	}
	if !ok {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q", ErrNotFound, runID)
	}
	if run.SessionID != workerID {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q does not belong to worker %q", ErrInvalid, runID, workerID)
	}
	if run.Status != domain.ReviewRunComplete || run.Verdict == domain.VerdictNone {
		return domain.ReviewRun{}, fmt.Errorf("%w: review run %q has no completed verdict to publish", ErrInvalid, runID)
	}
	if run.PublishState == domain.ReviewPublishPublished {
		return run, nil
	}
	// Stored facts can be stale. A marker still proves an existing publication
	// when the provider cannot confirm that a new POST is safe.
	var refreshErr error
	if s.prRefresher == nil {
		refreshErr = errors.New("pull request refresher unavailable")
	} else {
		refreshCtx, cancel := context.WithTimeout(ctx, prRefreshTimeout)
		refreshErr = s.prRefresher.RefreshPR(refreshCtx, workerID, run.PRURL)
		cancel()
	}
	if refreshErr != nil {
		s.publishOne(ctx, workerID, &run, publishReconcile, fmt.Sprintf("pull request metadata could not be confirmed (%v); retry `ao review publish --session %s --run %s` when the provider is available", refreshErr, workerID, run.ID))
	} else {
		s.publishOne(ctx, workerID, &run, publishExplicit, "")
	}
	published, _, err := s.store.GetReviewRun(ctx, runID)
	if err != nil {
		return run, nil
	}
	return published, nil
}

// publishMode names the caller of one publication attempt. The budget of the
// automatic recovery (fork issue #407) gates only publishAuto: submit-time
// publication is the run's first, unavoidable attempt, and an operator's
// explicit `ao review publish` is the manual recovery the budget must keep
// available — both still reconcile against the provider before posting, so
// neither can duplicate a review.
type publishMode int

const (
	publishSubmit publishMode = iota
	publishExplicit
	publishAuto
	// publishReconcile is a recovery pass that must not post: the pull
	// request's current metadata could not be confirmed, so it only
	// reconciles the existing-publication proof and records a reason (fork
	// issue #407).
	publishReconcile
)

// publishOne runs one publication attempt for the run under the publish mutex.
// It reports whether the attempt ended with an outcome-unknown POST failure —
// the ambiguity the automatic recovery (fork issue #407) reconciles and retries
// on a bounded budget — so the caller can arm one follow-up pass. For a
// publishReconcile pass, unconfirmedReason is the recorded reason the pass
// could not confirm the pull request's current metadata; the other modes pass "".
func (s *Service) publishOne(ctx context.Context, workerID domain.SessionID, run *domain.ReviewRun, mode publishMode, unconfirmedReason string) bool {
	// The publish mutex serializes attempts, but the caller's run copy was
	// fetched before the lock: a concurrent identical submission may have
	// published and persisted the new state meanwhile. Re-read it so the
	// decision below uses the store, not a stale snapshot.
	current, ok, err := s.store.GetReviewRun(ctx, run.ID)
	if err != nil {
		// The current publication state is unreadable: publishing on a guess
		// could duplicate a review a concurrent submission already posted.
		// Record the failure so the CLI reports a reason instead of a bare
		// outcome-unknown.
		s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", fmt.Sprintf("publication state re-read failed: %v", err))
		return false
	}
	if !ok {
		// Same invariant as the error branch: the row is unreadable, so the
		// in-memory snapshot is a guess. Never publish on a guess.
		s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", "publication state row is missing; outcome unknown")
		return false
	}
	run.PublishState = current.PublishState
	run.PublishError = current.PublishError
	if current.GithubReviewID != "" {
		run.GithubReviewID = current.GithubReviewID
	}
	switch run.PublishState {
	case domain.ReviewPublishPublished:
		// The provider already holds this run's review; its id is recorded.
		return false
	case domain.ReviewPublishPublishing, domain.ReviewPublishUncertain:
		// The publish mutex guarantees no in-process attempt is running, so
		// this state predates the current process: either the daemon restarted
		// mid-publish or the final store write was lost. Ask the provider
		// whether the review actually landed before deciding anything — the
		// run's marker in a published review body is proof of publication.
		result, found, lookupErr := s.findPublishedReview(ctx, workerID, run)
		if lookupErr == nil && found {
			if result.Comment {
				// Fork issue #407: a manual PR comment — an operator's pasted
				// copy of the saved verdict — already carries this run's
				// outcome. Reposting would duplicate it, and it is not a
				// review, so it never counts as a published approval: record
				// the reference and keep the run's outcome separate.
				s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", fmt.Sprintf("a manual pull request comment already carries this run's verdict (%s); not republished as a review and not counted as an approval", publicationMatchRef(result)))
				return false
			}
			// Record the state the provider actually assigned; the provider's
			// word outranks any derivation from the verdict.
			state := domain.GithubReviewState(strings.TrimSpace(result.State))
			if !state.Valid() {
				state = ""
			}
			s.recordPublishState(ctx, run, domain.ReviewPublishPublished, result.ReviewID, state, "")
			return false
		}
		if mode == publishReconcile {
			// Fork issue #407: this pass could not confirm the pull request's
			// current metadata, so the open and head checks below would decide
			// on stored facts the provider may have moved past. The
			// reconciliation above stands (a found marker is provider proof);
			// posting on those facts does not — the reason names the manual
			// recovery instead.
			s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", unconfirmedReason)
			return false
		}
		if run.PublishState == domain.ReviewPublishPublishing && lookupErr == nil {
			// Definitive "not found": the interrupted attempt never created a
			// review, so completing the publication now cannot duplicate one.
			break
		}
		if mode == publishExplicit && run.PublishState == domain.ReviewPublishUncertain && lookupErr == nil {
			// Issue #402: an operator's explicit retry after a definitive
			// not-found lookup is the publish-only recovery the run was left
			// for — the provider provably holds no such review, so publishing
			// the saved result now cannot duplicate one. The automatic path
			// below keeps an unconfirmed uncertain outcome as-is instead.
			break
		}
		if mode == publishAuto && run.PublishState == domain.ReviewPublishUncertain && lookupErr == nil {
			// Issue #407: the automatic recovery may complete an uncertain
			// publication on the same proof as an explicit retry — a
			// definitive not-found — within its persisted attempt budget
			// (gated below).
			break
		}
		if mode == publishAuto && run.PublishAttempts >= maxPublicationAttempts {
			// The automatic budget is spent; keep the run uncertain with the
			// reason and the manual option instead of posting again.
			s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", exhaustedPublicationError(workerID, run))
			return false
		}
		if run.PublishState == domain.ReviewPublishPublishing {
			// No proof either way; keep reporting the interruption instead of
			// reposting on a guess.
			s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", "publication interrupted by a daemon restart; outcome unknown")
		}
		if run.PublishState == domain.ReviewPublishUncertain && lookupErr != nil {
			// Issue #402: an inconclusive reconciliation keeps the run
			// uncertain, but the operator is owed the reason and the next step
			// instead of a silent return.
			s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", fmt.Sprintf("publication check failed: %v; retry the publication — it reconciles against the provider before posting", lookupErr))
		}
		// An unconfirmed uncertain outcome stays reported: recovery only ever
		// upgrades to published on proof, never reposts blindly.
		return false
	default:
		// Pending and failed runs skip lookup, but still require a fresh PR.
		if mode == publishReconcile {
			s.recordPublishState(ctx, run, domain.ReviewPublishFailed, "", "", unconfirmedReason)
			return false
		}
	}
	if mode == publishAuto && run.PublishAttempts >= maxPublicationAttempts {
		s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", exhaustedPublicationError(workerID, run))
		return false
	}
	pr, ok := s.publishTarget(ctx, workerID, run.PRURL)
	if !ok {
		s.recordPublishState(ctx, run, domain.ReviewPublishFailed, "", "", "the run's pull request is not tracked for this worker session")
		return false
	}
	if pr.Closed || pr.Merged {
		s.recordPublishState(ctx, run, domain.ReviewPublishFailed, "", "", "pull request is not open")
		return false
	}
	// Issue #402: publication is pinned to the exact commit the pass reviewed.
	// A newer PR head means the verdict is about code that is no longer on the
	// PR, so publishing it there would look like an approval of the wrong
	// change; the run is failed with the reason instead.
	if (mode == publishExplicit || mode == publishAuto) && strings.TrimSpace(pr.HeadSHA) == "" {
		// Only an unresolved POST belongs in the startup recovery sweep.
		state := domain.ReviewPublishFailed
		if run.PublishState == domain.ReviewPublishPublishing || run.PublishState == domain.ReviewPublishUncertain {
			state = domain.ReviewPublishUncertain
		}
		s.recordPublishState(ctx, run, state, "", "", "pull request head is unknown; retry publication when the provider reports the current commit")
		return false
	}
	if pr.HeadSHA != "" && pr.HeadSHA != run.TargetSHA {
		s.recordPublishState(ctx, run, domain.ReviewPublishFailed, "", "", fmt.Sprintf("pull request head %.12s has moved past the reviewed commit %.12s; rerun the review instead of publishing a stale verdict", pr.HeadSHA, run.TargetSHA))
		return false
	}
	ref, err := reviewRequestRef(pr)
	if err != nil {
		s.recordPublishState(ctx, run, domain.ReviewPublishFailed, "", "", err.Error())
		return false
	}
	// Persist the attempt before the external request: if the daemon dies
	// mid-publish, the next submission must see the attempt instead of silently
	// reposting.
	if _, err := s.store.UpdateReviewRunPublication(ctx, run.ID, domain.ReviewPublishPublishing, "", "", ""); err != nil {
		return false
	}
	run.PublishState = domain.ReviewPublishPublishing
	// Fork issue #407: charge this POST to the run's persisted attempt budget
	// before the call. A lost budget write leaves the run publishing — outcome
	// unknown — so nothing reposts it on a guess.
	attempts, attemptsErr := s.store.IncrementReviewRunPublishAttempts(ctx, run.ID)
	if attemptsErr != nil {
		s.recordPublishState(ctx, run, domain.ReviewPublishUncertain, "", "", fmt.Sprintf("publication attempt count failed: %v", attemptsErr))
		return false
	}
	run.PublishAttempts = attempts
	return publishVerdict(ctx, s.publisher, ref, run, s.recordPublishState)
}

// publishVerdict submits a session review with the self-review fallback.
// The caller durably records intent first.
func publishVerdict(ctx context.Context, publisher ports.SCMReviewPublisher, ref ports.SCMPRRef, run *domain.ReviewRun, record func(context.Context, *domain.ReviewRun, domain.ReviewRunPublishState, string, domain.GithubReviewState, string)) bool {
	comments := make([]ports.SCMReviewComment, 0, len(run.Findings))
	for _, finding := range run.Findings {
		comments = append(comments, ports.SCMReviewComment{Path: finding.Path, Line: finding.Line, Body: finding.Body})
	}
	// The verdict event carries the machine-readable verdict on the provider:
	// APPROVED or CHANGES_REQUESTED. GitHub rejects both from the PR author's
	// own account (self-review), so a definitive rejection of a verdict event
	// falls back to one explicit COMMENT attempt whose reason and resulting
	// state are recorded — the loss of the verdict state stays visible in
	// review_run instead of degrading silently.
	event := contract.ReviewEventForVerdict(run.Verdict)
	result, err := publisher.PublishReview(ctx, ports.SCMReviewPublishRequest{PR: ref, CommitSHA: run.TargetSHA, Event: event, Body: run.Body + "\n\n" + reviewPublishMarker(run), Comments: comments})
	if err != nil {
		// An unknown-outcome failure (transport outage, 5xx — the adapter
		// classifies them) or a cancelled call means the review may or may not
		// exist at the provider. Record uncertainty so nothing reposts it
		// blindly; only a definitive provider rejection is a failed publish.
		if publishOutcomeUnknown(err) {
			// Fork issue #407: this is the timeout whose outcome the automatic
			// recovery exists for — report it and arm one bounded background
			// pass (the true return is what schedules it).
			record(ctx, run, domain.ReviewPublishUncertain, "", "", fmt.Sprintf("publication outcome unknown: %v", err))
			return true
		}
		if event != "COMMENT" {
			reason := fmt.Sprintf("published as COMMENT: provider rejected %s (%v)", event, err)
			slog.Default().WarnContext(ctx, "review verdict event rejected; publishing as COMMENT", "run", run.ID, "event", event, "err", err)
			fallback, fallbackErr := publisher.PublishReview(ctx, ports.SCMReviewPublishRequest{PR: ref, CommitSHA: run.TargetSHA, Event: "COMMENT", Body: run.Body + "\n\n" + reviewPublishMarker(run), Comments: comments})
			switch {
			case fallbackErr == nil:
				record(ctx, run, domain.ReviewPublishPublished, fallback.ReviewID, githubStateFromPublication(fallback, "COMMENT"), reason)
			case publishOutcomeUnknown(fallbackErr):
				// The fallback may have landed; record uncertainty rather than
				// failing, so recovery reconciles against the provider.
				record(ctx, run, domain.ReviewPublishUncertain, "", "", fmt.Sprintf("COMMENT fallback outcome unknown: %v", fallbackErr))
				return true
			default:
				if len(comments) == 0 {
					// The body-only attempt below is identical to the COMMENT
					// fallback just rejected: nothing left to try.
					record(ctx, run, domain.ReviewPublishFailed, "", "", err.Error())
					return false
				}
				// Issue #221: with findings attached, the fallback can fail for
				// a reason the event fallback cannot fix — GitHub validates each
				// inline anchor (path/line) against the reviewed diff and answers
				// 422 for lines outside it, deterministically. Retrying those
				// comments can never succeed, so the last rung republishes
				// body-only with the findings folded into the body as text,
				// keeping each finding's meaning and its path:line binding.
				// Both rejections were definitive (4xx ⇒ no review was created),
				// so this attempt cannot duplicate anything.
				reason := fmt.Sprintf("published as body-only COMMENT: provider rejected %s (%v) and the inline comments (%v)", event, err, fallbackErr)
				slog.Default().WarnContext(ctx, "review inline comments rejected; publishing findings as body text", "run", run.ID, "event", event, "err", err, "fallbackErr", fallbackErr)
				bodyOnly, lastErr := publisher.PublishReview(ctx, ports.SCMReviewPublishRequest{PR: ref, CommitSHA: run.TargetSHA, Event: "COMMENT", Body: run.Body + "\n\n" + renderFindingsAsText(run.Findings) + "\n\n" + reviewPublishMarker(run)})
				switch {
				case lastErr == nil:
					record(ctx, run, domain.ReviewPublishPublished, bodyOnly.ReviewID, githubStateFromPublication(bodyOnly, "COMMENT"), reason)
				case publishOutcomeUnknown(lastErr):
					// The body-only attempt may have landed; same uncertainty
					// contract as the COMMENT fallback above.
					record(ctx, run, domain.ReviewPublishUncertain, "", "", fmt.Sprintf("body-only COMMENT outcome unknown: %v", lastErr))
					return true
				default:
					// Report the verdict-event rejection: it is the cause the run
					// was published for, and no review exists to reconcile.
					record(ctx, run, domain.ReviewPublishFailed, "", "", err.Error())
				}
			}
			return false
		}
		record(ctx, run, domain.ReviewPublishFailed, "", "", err.Error())
		return false
	}
	record(ctx, run, domain.ReviewPublishPublished, result.ReviewID, githubStateFromPublication(result, event), "")
	return false
}

// publishOutcomeUnknown reports whether a publication failure leaves the
// review's existence at the provider unresolved.
func publishOutcomeUnknown(err error) bool {
	return errors.Is(err, ports.ErrSCMPublishOutcomeUnknown) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// githubStateFromPublication prefers the provider-reported review state and
// falls back to the state the requested event produces when accepted.
func githubStateFromPublication(result ports.SCMReviewPublishResult, event string) domain.GithubReviewState {
	if state := domain.GithubReviewState(strings.TrimSpace(result.State)); state.Valid() {
		return state
	}
	return contract.GithubStateForEvent(event)
}

func (s *Service) recordPublishState(ctx context.Context, run *domain.ReviewRun, state domain.ReviewRunPublishState, githubReviewID string, githubReviewState domain.GithubReviewState, publishError string) {
	if _, err := s.store.UpdateReviewRunPublication(ctx, run.ID, state, githubReviewID, string(githubReviewState), publishError); err != nil {
		return
	}
	run.PublishState = state
	run.PublishError = publishError
	if githubReviewID != "" {
		run.GithubReviewID = githubReviewID
	}
	if githubReviewState.Valid() {
		run.GithubReviewState = githubReviewState
	}
}

// reviewPublishMarker is the invisible marker the daemon embeds in every
// published review body. FindPublishedReview matches on it, so a publication
// whose outcome was lost can be reconciled with the provider instead of being
// guessed or duplicated.
func reviewPublishMarker(run *domain.ReviewRun) string {
	return fmt.Sprintf("<!-- ao-review-run:%s -->", run.ID)
}

// renderFindingsAsText folds inline findings into a body-safe list for the
// body-only fallback: the provider rejected the structured anchors, so each
// finding keeps its path:line binding as text instead of as a review comment.
func renderFindingsAsText(findings []domain.ReviewFinding) string {
	var b strings.Builder
	b.WriteString("**Inline findings (the provider rejected inline anchors; kept as text):**")
	writeFindings(&b, findings)
	return b.String()
}

func writeFindings(b *strings.Builder, findings []domain.ReviewFinding) {
	for _, finding := range findings {
		fmt.Fprintf(b, "\n- `%s:%d` — %s", finding.Path, finding.Line, finding.Body)
	}
}

// findPublishedReview asks the provider whether this run's publication already
// exists — its own review by the embedded marker, or a manual comment carrying
// the saved verdict (fork issue #407). An error means "no information" — the
// lookup capability is optional and the lookup itself can fail — never "not
// found"; callers must keep treating the run's outcome as unknown in that case.
func (s *Service) findPublishedReview(ctx context.Context, workerID domain.SessionID, run *domain.ReviewRun) (ports.SCMReviewPublicationMatch, bool, error) {
	finder, ok := s.publisher.(ports.SCMReviewPublicationFinder)
	if !ok {
		return ports.SCMReviewPublicationMatch{}, false, fmt.Errorf("review publication lookup is not supported by the configured provider")
	}
	pr, ok := s.publishTarget(ctx, workerID, run.PRURL)
	if !ok {
		return ports.SCMReviewPublicationMatch{}, false, fmt.Errorf("the run's pull request is not tracked for this worker session")
	}
	if pr.Closed || pr.Merged {
		return ports.SCMReviewPublicationMatch{}, false, fmt.Errorf("pull request is not open")
	}
	ref, err := reviewRequestRef(pr)
	if err != nil {
		return ports.SCMReviewPublicationMatch{}, false, err
	}
	return finder.FindPublishedReview(ctx, ref, ports.SCMReviewPublicationLookup{BodyMarker: reviewPublishMarker(run), Body: run.Body})
}

// publicationMatchRef names a looked-up publication for a human-readable
// reason: its URL when the provider reported one, its id otherwise.
func publicationMatchRef(match ports.SCMReviewPublicationMatch) string {
	if strings.TrimSpace(match.HTMLURL) != "" {
		return strings.TrimSpace(match.HTMLURL)
	}
	return "id " + match.ReviewID
}

// publishTarget resolves the tracked PR a run's publication goes to.
func (s *Service) publishTarget(ctx context.Context, workerID domain.SessionID, prURL string) (domain.PullRequest, bool) {
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return domain.PullRequest{}, false
	}
	return selectRereviewPR(prs, prURL)
}

func (s *Service) emitReviewNotification(ctx context.Context, run domain.ReviewRun) {
	if s.notifications == nil {
		return
	}
	session, ok, err := s.store.GetSession(ctx, run.SessionID)
	if err != nil || !ok {
		slog.Default().WarnContext(ctx, "review notification session lookup failed", "session", run.SessionID, "run", run.ID, "err", err)
		return
	}
	intent := ports.NotificationIntent{
		SessionID: session.ID, ProjectID: session.ProjectID, PRURL: run.PRURL,
		SessionDisplayName: session.DisplayName, CreatedAt: s.clock(), SourceKey: "review_run:" + run.ID,
	}
	if run.Verdict == domain.VerdictChangesRequested {
		intent.Type = domain.NotificationReviewChangesRequested
	} else {
		intent.Type = domain.NotificationReviewCompleted
	}
	prs, listErr := s.store.ListPRsBySession(ctx, run.SessionID)
	if listErr == nil {
		for _, pr := range prs {
			if pr.URL == run.PRURL || pr.HTMLURL == run.PRURL {
				intent.PRNumber, intent.PRTitle = pr.Number, pr.Title
				break
			}
		}
	}
	if err := s.notifications.Notify(ctx, intent); err != nil {
		slog.Default().WarnContext(ctx, "review notification failed", "session", run.SessionID, "run", run.ID, "err", err)
	}
}

func (s *Service) deliverSubmitted(ctx context.Context, workerID domain.SessionID, runs []domain.ReviewRun) ([]domain.ReviewRun, error) {
	deliverable, err := s.deliverableRuns(ctx, workerID, runs)
	if err != nil {
		return nil, err
	}
	if len(deliverable) == 0 {
		return nil, nil
	}
	results := reviewResults(workerID, deliverable)
	outcome, err := s.lifecycle.ApplyReviewBatch(ctx, workerID, results[0].BatchID, results)
	if err != nil {
		return nil, err
	}
	if outcome != lifecycle.ReviewDeliverySent {
		// The nudge did not reach the worker (busy, awaiting the user, or the
		// send failed): the verdict stays owed, so arm the retry pass (fork
		// issue #539) instead of dropping it with the submission.
		s.armDeliveryRetry()
		return nil, nil
	}
	deliveredAt := s.clock()
	delivered := make([]domain.ReviewRun, 0, len(deliverable))
	for _, run := range deliverable {
		updated, err := s.store.MarkReviewRunDelivered(ctx, run.ID, deliveredAt)
		if err != nil {
			return nil, err
		}
		if updated {
			run.Status = domain.ReviewRunDelivered
			run.DeliveredAt = &deliveredAt
			delivered = append(delivered, run)
		}
	}
	return delivered, nil
}

func (s *Service) deliverableRuns(ctx context.Context, workerID domain.SessionID, runs []domain.ReviewRun) ([]domain.ReviewRun, error) {
	currentHeads, err := s.currentHeadsByPR(ctx, workerID)
	if err != nil {
		return nil, err
	}
	deliverable := make([]domain.ReviewRun, 0, len(runs))
	for _, run := range runs {
		if run.Status != domain.ReviewRunComplete || run.DeliveredAt != nil || !run.AutoInjectReview {
			continue
		}
		if currentHeads[run.PRURL] != run.TargetSHA {
			continue
		}
		deliverable = append(deliverable, run)
	}
	return deliverable, nil
}

func reviewResults(workerID domain.SessionID, runs []domain.ReviewRun) []lifecycle.ReviewResult {
	results := make([]lifecycle.ReviewResult, 0, len(runs))
	for _, run := range runs {
		results = append(results, lifecycle.ReviewResult{
			RunID:          run.ID,
			BatchID:        run.BatchID,
			WorkerID:       workerID,
			PRURL:          run.PRURL,
			TargetSHA:      run.TargetSHA,
			Verdict:        run.Verdict,
			Body:           reviewFeedbackBody(run),
			GithubReviewID: run.GithubReviewID,
			DeliveredAt:    run.DeliveredAt,
		})
	}
	return results
}

// reviewFeedbackBody renders the worker-facing review text: the reviewer's
// summary body followed by the inline findings, so findings survive in worker
// feedback even though the provider holds the anchored copies. An approved run
// carries no findings, so it delivers as a short factual receipt instead.
func reviewFeedbackBody(run domain.ReviewRun) string {
	if run.Verdict == domain.VerdictApproved {
		return fmt.Sprintf("review approved: %s, head %s up to date", run.PRURL, run.TargetSHA)
	}
	if len(run.Findings) == 0 {
		return run.Body
	}
	var b strings.Builder
	b.WriteString(strings.TrimRight(run.Body, "\n"))
	b.WriteString("\n\nInline findings:\n")
	for _, finding := range run.Findings {
		fmt.Fprintf(&b, "- `%s:%d` — %s\n", finding.Path, finding.Line, finding.Body)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (s *Service) currentHeadsByPR(ctx context.Context, workerID domain.SessionID) (map[string]string, error) {
	prs, err := s.store.ListPRsBySession(ctx, workerID)
	if err != nil {
		return nil, err
	}
	current := make(map[string]string, len(prs))
	for _, pr := range prs {
		current[pr.URL] = pr.HeadSHA
	}
	return current, nil
}

// List returns a worker's review state.
func (s *Service) List(ctx context.Context, workerID domain.SessionID) (reviewcore.SessionReviews, error) {
	return s.engine.List(ctx, workerID)
}

// SendMessageToReviewer types a free-form message into the terminal reviewer
// pane named by ref (the reviewerHandleId from `ao review ls --json`). It backs
// `ao send --session <reviewer-handle>`: reviewer panes have no session row, so
// the ordinary session send cannot resolve them.
func (s *Service) SendMessageToReviewer(ctx context.Context, ref, message string) error {
	return s.engine.SendMessageToReviewerHandle(ctx, ref, message)
}

// ArchiveReviewer retires the reviewer surface while preserving its history.
func (s *Service) ArchiveReviewer(ctx context.Context, workerID domain.SessionID) error {
	return s.engine.ArchiveReviewer(ctx, workerID)
}

func validateVerdict(verdict domain.ReviewVerdict, body string, findings []domain.ReviewFinding) error {
	if !verdict.Valid() {
		return fmt.Errorf("%w: verdict must be %q or %q", ErrInvalid, domain.VerdictApproved, domain.VerdictChangesRequested)
	}
	if verdict == domain.VerdictChangesRequested && body == "" {
		return fmt.Errorf("%w: a changes_requested review requires a body", ErrInvalid)
	}
	for _, finding := range findings {
		if finding.Path == "" || finding.Body == "" || finding.Line <= 0 {
			return fmt.Errorf("%w: each inline finding requires a path, a positive line, and a single-line body", ErrInvalid)
		}
		if strings.ContainsAny(finding.Body, "\n\r") {
			return fmt.Errorf("%w: inline finding bodies must be single-line; multi-line prose belongs in the review body", ErrInvalid)
		}
	}
	return nil
}
