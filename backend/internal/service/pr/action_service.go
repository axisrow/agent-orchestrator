package pr

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
)

var (
	prNumberPattern = regexp.MustCompile(`^[1-9]\d*$`)
	gitSHAPattern   = regexp.MustCompile(`^[0-9a-fA-F]{40}([0-9a-fA-F]{24})?$`)
)

type actionStore interface {
	GetPR(ctx context.Context, url string) (domain.PullRequest, bool, error)
	ListPublishedReviewGitHubIDsByPR(ctx context.Context, prURL string) ([]string, error)
	GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error)
	GetProject(ctx context.Context, id string) (domain.ProjectRecord, bool, error)
	ListQARunsBySession(ctx context.Context, id domain.SessionID) ([]domain.QARun, error)
}

type resolveStore interface {
	actionStore
	GetPRByNumber(ctx context.Context, number int) (domain.PullRequest, bool, error)
	ListChecks(ctx context.Context, prURL string) ([]domain.PullRequestCheck, error)
	ListPRComments(ctx context.Context, prURL string) ([]domain.PullRequestComment, error)
	ListPRReviewThreads(ctx context.Context, prURL string) ([]domain.PullRequestReviewThread, error)
	ListPRReviews(ctx context.Context, prURL string) ([]domain.PullRequestReview, error)
}

type resolveNumberCounter interface {
	CountActivePRsByNumber(context.Context, int) (int, error)
}

type actionReader interface {
	FetchPullRequests(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error)
	FetchReviewThreads(ctx context.Context, ref ports.SCMPRRef) (ports.SCMReviewObservation, error)
}

type actionLifecycle interface {
	ApplySCMObservation(ctx context.Context, sessionID domain.SessionID, obs ports.SCMObservation) error
}

type mergeStateWriter interface {
	MarkPRMerged(ctx context.Context, prURL string, outcome ports.SCMPRObservation, mergedAt time.Time) error
}

// mergeRefreshAttempts bounds the merge-action provider refresh: one retry
// absorbs a single transient provider failure before the user sees an error.
const mergeRefreshAttempts = 2

// ActionDeps contains the storage and SCM boundaries used by ActionService.
type ActionDeps struct {
	ReadyMarker    ports.SCMReadyMarker
	RefreshSession func(domain.SessionID)

	Store        actionStore
	ResolveStore resolveStore
	Merger       ports.SCMMerger
	Reader       actionReader
	Resolver     ports.SCMReviewResolver
	Writer       ports.SCMWriter
	MergeWriter  mergeStateWriter
	Lifecycle    actionLifecycle
	Clock        func() time.Time
	Logger       *slog.Logger
	// RetryBackoff waits between bounded refresh retries and before the
	// ambiguous-merge recheck. Zero defaults to mergeRefreshBackoff.
	RetryBackoff time.Duration
	// ThreadWriter updates one resolved thread and its comments without
	// replacing a potentially newer SCM observation.
	ThreadWriter interface {
		MarkPRReviewThreadResolved(context.Context, string, string) error
	}
	// BaseChanger retargets a pull request's base branch; nil where unsupported.
	BaseChanger ports.SCMBaseChanger
	// RepoReader reads repository facts such as the default branch; nil where
	// unsupported.
	RepoReader ports.SCMRepoReader
	// BaseLister lists open pull requests by their base branch, the read that
	// finds the children of a merged stack layer; nil where unsupported.
	BaseLister ports.SCMBaseBranchPRLister
}

// mergeRefreshBackoff is the wait between bounded refresh retries and before
// the ambiguous-merge recheck.
const mergeRefreshBackoff = 1500 * time.Millisecond

// ActionService validates current pull request state before applying mutations.
type ActionService struct {
	readyMarker    ports.SCMReadyMarker
	refreshSession func(domain.SessionID)

	store        actionStore
	resolve      resolveStore
	merger       ports.SCMMerger
	reader       actionReader
	resolver     ports.SCMReviewResolver
	mergeWriter  mergeStateWriter
	lifecycle    actionLifecycle
	clock        func() time.Time
	logger       *slog.Logger
	retryBackoff time.Duration
	threadWriter interface {
		MarkPRReviewThreadResolved(context.Context, string, string) error
	}
	baseChanger ports.SCMBaseChanger
	repoReader  ports.SCMRepoReader
	baseLister  ports.SCMBaseBranchPRLister
}

var _ ActionManager = (*ActionService)(nil)

// NewActionService builds the guarded pull request action service.
func NewActionService(deps ActionDeps) *ActionService {
	resolve := deps.ResolveStore
	if resolve == nil {
		resolve, _ = deps.Store.(resolveStore)
	}
	threadWriter := deps.ThreadWriter
	if threadWriter == nil {
		threadWriter, _ = deps.Writer.(interface {
			MarkPRReviewThreadResolved(context.Context, string, string) error
		})
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	logger := deps.Logger
	if logger == nil {
		logger = slog.Default()
	}
	retryBackoff := deps.RetryBackoff
	if retryBackoff <= 0 {
		retryBackoff = mergeRefreshBackoff
	}
	return &ActionService{
		readyMarker:    deps.ReadyMarker,
		refreshSession: deps.RefreshSession,

		store:        deps.Store,
		resolve:      resolve,
		merger:       deps.Merger,
		reader:       deps.Reader,
		resolver:     deps.Resolver,
		mergeWriter:  deps.MergeWriter,
		lifecycle:    deps.Lifecycle,
		clock:        clock,
		logger:       logger,
		retryBackoff: retryBackoff,
		threadWriter: threadWriter,
		baseChanger:  deps.BaseChanger,
		repoReader:   deps.RepoReader,
		baseLister:   deps.BaseLister,
	}
}

// GetIdentity resolves a tracked pull request by number for callers that must
// observe the exact URL and head SHA before mutating. An unknown head is a
// precondition failure: the caller cannot pin a merge to an unobserved head.
func (s *ActionService) GetIdentity(ctx context.Context, prID string) (Identity, error) {
	if s.resolve == nil {
		return Identity{}, errors.New("pr: identity action is not configured")
	}
	number, err := parsePRNumber(strings.TrimSpace(prID))
	if err != nil {
		return Identity{}, fmt.Errorf("%w: invalid pull request identity", ErrInvalidPR)
	}
	pr, err := s.lookupPRByNumber(ctx, number)
	if err != nil {
		return Identity{}, err
	}
	if !gitSHAPattern.MatchString(strings.TrimSpace(pr.HeadSHA)) {
		return Identity{}, fmt.Errorf("%w: pull request head is unknown", ErrPRPreconditions)
	}
	return Identity{Number: pr.Number, URL: pr.URL, HeadSHA: pr.HeadSHA}, nil
}

// Merge re-fetches authoritative SCM state and then squash-merges only the
// exact head the user saw. The provider repeats the SHA guard atomically.
func (s *ActionService) Merge(ctx context.Context, request MergeRequest) (MergeResult, error) {
	return s.mergeWithFinalCheck(ctx, request, nil)
}

// mergeWithFinalCheck shares the ordinary action with the private automatic
// controller. Manual Merge never supplies this hook. The automatic hook sees
// the actual later provider refresh and runs immediately before the write.
func (s *ActionService) mergeWithFinalCheck(ctx context.Context, request MergeRequest, finalCheck func(context.Context, domain.PullRequest, ports.SCMObservation, ports.SCMReviewObservation) error) (MergeResult, error) {
	prNumber, err := parsePRNumber(request.PRID)
	if err != nil || strings.TrimSpace(request.PRURL) == "" {
		return MergeResult{}, fmt.Errorf("%w: invalid pull request identity", ErrInvalidPR)
	}
	if s.store == nil || s.merger == nil || s.reader == nil {
		return MergeResult{}, errors.New("pr: merge action is not configured")
	}
	expectedHead := strings.ToLower(strings.TrimSpace(request.ExpectedHeadSHA))
	if !gitSHAPattern.MatchString(expectedHead) {
		return MergeResult{}, fmt.Errorf("%w: invalid expected head", ErrInvalidPR)
	}

	tracked, ok, err := s.store.GetPR(ctx, request.PRURL)
	if err != nil {
		return MergeResult{}, fmt.Errorf("load pull request: %w", err)
	}
	if !ok || tracked.Number != prNumber {
		return MergeResult{}, ErrPRNotFound
	}
	if tracked.Draft || tracked.Merged || tracked.Closed {
		return MergeResult{}, ErrPRNotMergeable
	}
	if !gitSHAPattern.MatchString(strings.TrimSpace(tracked.HeadSHA)) {
		return MergeResult{}, fmt.Errorf("%w: pull request head is unknown", ErrPRPreconditions)
	}
	if !strings.EqualFold(expectedHead, tracked.HeadSHA) {
		return MergeResult{}, ErrPRHeadChanged
	}

	repo, ok := scmRepoForPR(tracked)
	if !ok {
		return MergeResult{}, fmt.Errorf("%w: pull request repository is unknown", ErrPRPreconditions)
	}
	ref := ports.SCMPRRef{Repo: repo, Number: tracked.Number, URL: tracked.URL}
	started := s.clock()
	fresh, review, refreshRetries, err := s.refreshMergeReadinessWithRetry(ctx, ref)
	if err != nil {
		return MergeResult{}, err
	}
	if !strings.EqualFold(fresh.PR.HeadSHA, expectedHead) {
		return MergeResult{}, ErrPRHeadChanged
	}
	// The provider already merged this PR (an earlier click whose response was
	// lost, or an outside merge). Report success instead of erroring on the
	// readiness guard or attempting a second squash.
	if fresh.PR.Merged {
		if finalCheck != nil {
			// Automatic outcomes belong to exact durable terminal reconciliation.
			return MergeResult{}, ErrPRPreconditions
		}
		s.logger.Info("pr merge action found the pull request already merged", "pr", tracked.URL, "refresh_retries", refreshRetries, "duration", s.clock().Sub(started))
		s.persistMergedOutcome(ctx, tracked, fresh, fresh.PR.MergeCommitSHA)
		s.logNonDefaultBaseMerge(ctx, repo, fresh.PR, fresh.PR.MergeCommitSHA)
		result := mergedResultFromObservation(tracked, fresh, s.clock())
		result.Retargetable = s.retargetableChildren(ctx, repo, fresh.PR.SourceBranch, []int{tracked.Number})
		return result, nil
	}
	published, err := s.publishedReviewIDs(ctx, tracked.URL)
	if err != nil {
		return MergeResult{}, err
	}
	if !readyToMerge(fresh, review, published) {
		return MergeResult{}, ErrPRPreconditions
	}
	if err := s.requirePassedQA(ctx, tracked, expectedHead); err != nil {
		return MergeResult{}, err
	}
	if finalCheck != nil {
		if err := finalCheck(ctx, tracked, fresh, review); err != nil {
			return MergeResult{}, err
		}
	}

	out, err := s.merger.MergePullRequest(ctx, ports.SCMMergeRequest{PR: ref, ExpectedHeadSHA: expectedHead, Method: ports.SCMMergeSquash})
	if err != nil {
		switch {
		case errors.Is(err, ports.ErrSCMNotFound):
			return MergeResult{}, fmt.Errorf("%w: %w", ErrPRNotFound, err)
		case errors.Is(err, ports.ErrSCMHeadChanged):
			return MergeResult{}, fmt.Errorf("%w: %w", ErrPRHeadChanged, err)
		case errors.Is(err, ports.ErrSCMNotMergeable):
			return MergeResult{}, fmt.Errorf("%w: %w", ErrPRNotMergeable, err)
		default:
			if finalCheck != nil {
				// The controller must reconcile the exact durable intent; do not
				// apply manual eager readback, projection or lifecycle effects.
				return MergeResult{}, fmt.Errorf("merge pull request: %w", err)
			}
			// The squash may have landed before the failure: an ambiguous error
			// gets one recheck, and an already-merged provider state wins over
			// surfacing an error the user would answer with a duplicate click.
			if rechecked, ok := s.recheckMerged(ctx, ref); ok {
				s.logger.Info("pr merge action found the pull request already merged after an ambiguous failure", "pr", tracked.URL, "duration", s.clock().Sub(started), "err", err)
				// A different head was merged outside this SHA-guarded
				// request. Record the provider outcome without crediting AO.
				if !strings.EqualFold(rechecked.PR.HeadSHA, expectedHead) {
					s.persistMergedOutcome(ports.WithMergeInitiator(ctx, ""), tracked, rechecked, rechecked.PR.MergeCommitSHA)
					return MergeResult{}, ErrPRHeadChanged
				}
				s.persistMergedOutcome(ctx, tracked, rechecked, rechecked.PR.MergeCommitSHA)
				s.logNonDefaultBaseMerge(ctx, repo, rechecked.PR, rechecked.PR.MergeCommitSHA)
				result := mergedResultFromObservation(tracked, rechecked, s.clock())
				result.Retargetable = s.retargetableChildren(ctx, repo, rechecked.PR.SourceBranch, []int{tracked.Number})
				return result, nil
			}
			return MergeResult{}, fmt.Errorf("merge pull request: %w", err)
		}
	}
	if finalCheck != nil {
		// The provider response is not a durable terminal observation. Return
		// only the raw effect receipt; exact reconciliation owns projection.
		return MergeResult{PRNumber: tracked.Number, Method: string(ports.SCMMergeSquash), MergeCommitSHA: out.MergeCommitSHA}, nil
	}
	s.logger.Info("pr merge action completed", "pr", tracked.URL, "refresh_retries", refreshRetries, "duration", s.clock().Sub(started))
	mergedAt := s.persistMergedOutcome(ctx, tracked, fresh, out.MergeCommitSHA)
	s.logNonDefaultBaseMerge(ctx, repo, fresh.PR, out.MergeCommitSHA)
	return MergeResult{
		PRNumber:       tracked.Number,
		Method:         string(ports.SCMMergeSquash),
		State:          domain.PRStateMerged,
		MergeCommitSHA: out.MergeCommitSHA,
		StateChangedAt: mergedAt,
		Retargetable:   s.retargetableChildren(ctx, repo, fresh.PR.SourceBranch, []int{tracked.Number}),
	}, nil
}

// persistMergedOutcome eagerly records a provider-confirmed merge in local
// state and notifies the session lifecycle — for every success path, including
// already-merged outcomes: a terminated session is never reconciled by the
// observer (discoverSubjects skips it), so its merge notice must not wait for
// a background tick. Errors are log-only: the remote merge already happened
// and callers must keep receiving the authoritative success.
func (s *ActionService) persistMergedOutcome(ctx context.Context, tracked domain.PullRequest, fresh ports.SCMObservation, mergeCommitSHA string) time.Time {
	mergedAt := s.clock().UTC()
	fresh.PR.Draft = false
	fresh.PR.Merged = true
	fresh.PR.Closed = false
	fresh.PR.State = string(domain.PRStateMerged)
	fresh.PR.MergeCommitSHA = mergeCommitSHA
	persisted := false
	if s.mergeWriter != nil {
		if err := s.mergeWriter.MarkPRMerged(ctx, tracked.URL, fresh.PR, mergedAt); err != nil {
			s.logger.Error("pr merge succeeded but local state persistence failed", "pr", tracked.URL, "err", err)
		} else {
			persisted = true
		}
	}
	if persisted && s.lifecycle != nil {
		fresh.ObservedAt = mergedAt
		if err := s.lifecycle.ApplySCMObservation(ctx, tracked.SessionID, fresh); err != nil {
			s.logger.Error("pr merge succeeded but lifecycle notification failed", "session", tracked.SessionID, "pr", tracked.URL, "err", err)
		}
	}
	return mergedAt
}

// refreshMergeReadinessWithRetry runs the merge refresh with a bounded retry:
// a single transient provider failure is absorbed with one backoff wait, while
// not-found and readiness sentinels surface without retrying.
func (s *ActionService) refreshMergeReadinessWithRetry(ctx context.Context, ref ports.SCMPRRef) (ports.SCMObservation, ports.SCMReviewObservation, int, error) {
	var fresh ports.SCMObservation
	var review ports.SCMReviewObservation
	var retries int
	for attempt := 0; ; attempt++ {
		var err error
		fresh, review, err = s.fetchMergeReadiness(ctx, ref)
		if err == nil {
			return fresh, review, retries, nil
		}
		if !errors.Is(err, ErrPRProviderUnavailable) || attempt+1 >= mergeRefreshAttempts {
			if errors.Is(err, ErrPRProviderUnavailable) {
				s.logger.Warn("pr merge refresh failed after retries", "pr", ref.URL, "attempts", attempt+1, "err", err)
			}
			return ports.SCMObservation{}, ports.SCMReviewObservation{}, retries, err
		}
		retries++
		if waitErr := s.waitForRetry(ctx); waitErr != nil {
			return ports.SCMObservation{}, ports.SCMReviewObservation{}, retries, waitErr
		}
	}
}

// recheckMerged performs one delayed provider lookup to learn whether an
// ambiguously failed squash actually landed. Any non-merged outcome (including
// a failed lookup) reports false so the original merge error surfaces.
func (s *ActionService) recheckMerged(ctx context.Context, ref ports.SCMPRRef) (ports.SCMObservation, bool) {
	if err := s.waitForRetry(ctx); err != nil {
		return ports.SCMObservation{}, false
	}
	observations, err := s.reader.FetchPullRequests(ctx, []ports.SCMPRRef{ref})
	if err != nil {
		return ports.SCMObservation{}, false
	}
	if len(observations) == 1 && observations[0].Fetched && observations[0].PR.Merged &&
		observations[0].PR.Number == ref.Number && gitSHAPattern.MatchString(observations[0].PR.HeadSHA) {
		return observations[0], true
	}
	return ports.SCMObservation{}, false
}

func (s *ActionService) waitForRetry(ctx context.Context) error {
	timer := time.NewTimer(s.retryBackoff)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// mergedResultFromObservation reports a merged outcome the provider confirmed
// without a fresh squash: an earlier attempt or an outside merge won the race.
func mergedResultFromObservation(tracked domain.PullRequest, fresh ports.SCMObservation, now time.Time) MergeResult {
	changedAt := fresh.ObservedAt
	if changedAt.IsZero() {
		changedAt = now.UTC()
	}
	return MergeResult{
		PRNumber:       tracked.Number,
		Method:         string(ports.SCMMergeSquash),
		State:          domain.PRStateMerged,
		MergeCommitSHA: fresh.PR.MergeCommitSHA,
		StateChangedAt: changedAt,
	}
}

func (s *ActionService) fetchMergeReadiness(ctx context.Context, ref ports.SCMPRRef) (ports.SCMObservation, ports.SCMReviewObservation, error) {
	observations, err := s.reader.FetchPullRequests(ctx, []ports.SCMPRRef{ref})
	if err != nil {
		if errors.Is(err, ports.ErrSCMNotFound) {
			return ports.SCMObservation{}, ports.SCMReviewObservation{}, fmt.Errorf("%w: %w", ErrPRNotFound, err)
		}
		return ports.SCMObservation{}, ports.SCMReviewObservation{}, fmt.Errorf("%w: refresh pull request before merge: %w", ErrPRProviderUnavailable, err)
	}
	if len(observations) != 1 || !observations[0].Fetched || observations[0].PR.Number != ref.Number {
		// The multi-provider reader reports a failed provider fetch as an
		// unfetched placeholder carrying the cause in Error; a provider outage
		// must not masquerade as a missing PR.
		if len(observations) == 1 && observations[0].Error != nil && !errors.Is(observations[0].Error, ports.ErrSCMNotFound) {
			return ports.SCMObservation{}, ports.SCMReviewObservation{}, fmt.Errorf("%w: refresh pull request before merge: %w", ErrPRProviderUnavailable, observations[0].Error)
		}
		return ports.SCMObservation{}, ports.SCMReviewObservation{}, ErrPRNotFound
	}
	// Review readiness gates a new squash. An outage must not hide a
	// confirmed merge from Merge's exact-head check and reconciliation.
	if observations[0].PR.Merged {
		return observations[0], ports.SCMReviewObservation{}, nil
	}
	review, err := s.reader.FetchReviewThreads(ctx, ref)
	if err != nil {
		if errors.Is(err, ports.ErrSCMNotFound) {
			return ports.SCMObservation{}, ports.SCMReviewObservation{}, fmt.Errorf("%w: %w", ErrPRNotFound, err)
		}
		return ports.SCMObservation{}, ports.SCMReviewObservation{}, fmt.Errorf("%w: refresh pull request reviews before merge: %w", ErrPRProviderUnavailable, err)
	}
	return observations[0], review, nil
}

// publishedReviewIDs returns the provider review ids AO itself published for
// this PR. Comments under those reviews are AO's own findings, not human
// feedback, so they must not block a merge as unresolved human comments. A
// lookup failure degrades to an empty set: the pre-existing conservative
// behavior beats failing the merge on a storage hiccup.
func (s *ActionService) publishedReviewIDs(ctx context.Context, prURL string) (map[string]bool, error) {
	ids, err := s.store.ListPublishedReviewGitHubIDsByPR(ctx, prURL)
	if err != nil {
		return nil, fmt.Errorf("load published review ids: %w", err)
	}
	out := make(map[string]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// requirePassedQA uses the tracked PR's owning project and the freshly
// verified merge head. An enabled QA mode requires a completed passing run
// for this PR and commit; stale or unsuccessful QA must not authorize a merge.
// A missing project/session mapping or a storage error cannot silently turn
// an enabled gate off.
func (s *ActionService) requirePassedQA(ctx context.Context, pr domain.PullRequest, head string) error {
	if pr.SessionID == "" {
		return nil // No associated worker, hence no project QA policy.
	}
	session, ok, err := s.store.GetSession(ctx, pr.SessionID)
	if err != nil {
		return fmt.Errorf("%w: load QA policy session: %w", ErrPRPreconditions, err)
	}
	if !ok {
		return fmt.Errorf("%w: QA policy session unavailable", ErrPRPreconditions)
	}
	if session.ProjectID == "" {
		return nil
	}
	project, ok, err := s.store.GetProject(ctx, string(session.ProjectID))
	if err != nil {
		return fmt.Errorf("%w: load QA policy project: %w", ErrPRPreconditions, err)
	}
	if !ok {
		return fmt.Errorf("%w: QA policy project unavailable", ErrPRPreconditions)
	}
	switch qacore.Mode(project.Config.QAMode) {
	case qacore.ModeAuto, qacore.ModeManual:
	default:
		return nil
	}
	runs, err := s.store.ListQARunsBySession(ctx, pr.SessionID)
	if err != nil {
		return fmt.Errorf("%w: load QA acceptance results: %w", ErrPRPreconditions, err)
	}
	// Store orders runs newest first. A blocked or failed launch can be retried;
	// the newest run for this exact head determines readiness.
	for _, run := range runs {
		if run.PRURL != pr.URL || !strings.EqualFold(run.TargetSHA, head) {
			continue
		}
		if run.Status == domain.ReviewRunComplete && run.Verdict == domain.QAVerdictPassed {
			return nil
		}
		return fmt.Errorf("%w: QA has not passed current head (status=%s verdict=%s)", ErrPRPreconditions, run.Status, run.Verdict)
	}
	return fmt.Errorf("%w: QA pass required for current head", ErrPRPreconditions)
}

func readyToMerge(o ports.SCMObservation, review ports.SCMReviewObservation, publishedReviewIDs map[string]bool) bool {
	if o.PR.HeadSHA == "" || o.CI.HeadSHA != o.PR.HeadSHA || review.Partial || !approvalCoversHead(o, review) {
		return false
	}
	return domain.MergeReadiness{
		Draft:              o.PR.Draft,
		Merged:             o.PR.Merged,
		Closed:             o.PR.Closed,
		CI:                 domain.CIState(o.CI.Summary),
		Review:             domain.ReviewDecision(review.Decision),
		Mergeability:       domain.Mergeability(o.Mergeability.State),
		UnresolvedComments: hasUnresolvedHumanComments(review.Threads, publishedReviewIDs),
	}.ReadyToMerge()
}

// approvalCoversHead reports whether an approved decision was given on the head
// being merged. GitHub keeps an approval in force after later pushes unless the
// branch dismisses stale reviews, so the approving review's own commit decides.
// GitLab reports no commit per approval, so its decision stands as read.
func approvalCoversHead(o ports.SCMObservation, review ports.SCMReviewObservation) bool {
	if !strings.EqualFold(o.Provider, "github") {
		return true
	}
	// Mergeability came from an earlier read. A required or lost approval
	// on the review refresh must override that earlier mergeable status.
	if review.Decision != string(domain.ReviewApproved) {
		return review.Decision == string(domain.ReviewNone) && o.Review.Decision == string(domain.ReviewNone)
	}
	for _, r := range review.Reviews {
		if r.State == string(domain.ReviewApproved) && strings.EqualFold(strings.TrimSpace(r.TargetSHA), o.PR.HeadSHA) {
			return true
		}
	}
	return false
}

func hasUnresolvedHumanComments(threads []ports.SCMReviewThreadObservation, publishedReviewIDs map[string]bool) bool {
	for _, thread := range threads {
		if thread.Resolved {
			continue
		}
		for _, comment := range thread.Comments {
			if !comment.IsBot && !publishedReviewIDs[comment.ReviewID] {
				return true
			}
		}
	}
	return false
}

func parsePRNumber(value string) (int, error) {
	if !prNumberPattern.MatchString(value) {
		return 0, ErrInvalidPR
	}
	n, err := strconv.ParseInt(value, 10, 32)
	if err != nil || n <= 0 {
		return 0, ErrInvalidPR
	}
	return int(n), nil
}

func scmRepoForPR(pr domain.PullRequest) (ports.SCMRepo, bool) {
	parts := strings.Split(pr.Repo, "/")
	if len(parts) < 2 || strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[len(parts)-1]) == "" {
		return ports.SCMRepo{}, false
	}
	provider := strings.ToLower(strings.TrimSpace(pr.Provider))
	if provider == "" {
		provider = "github"
	}
	host := strings.ToLower(strings.TrimSpace(pr.Host))
	if host == "" && provider == "github" {
		host = "github.com"
	}
	return ports.SCMRepo{
		Provider: provider,
		Host:     host,
		Owner:    strings.Join(parts[:len(parts)-1], "/"),
		Name:     parts[len(parts)-1],
		Repo:     pr.Repo,
	}, true
}

// ResolveComments resolves provider review threads first and then marks each
// successful mutation locally. Empty commentIDs resolves every unresolved
// thread returned by the provider. Supplied IDs may be either provider thread
// IDs or comment IDs; comment IDs are mapped to their owning thread before the
// mutation. Resolve-all requires a complete provider listing; an explicit ID
// may still be used when it is present in a partial listing, while unknown IDs
// are rejected because the response cannot prove their membership.
func (s *ActionService) ResolveComments(ctx context.Context, prID string, commentIDs []string) (ResolveResult, error) {
	if s.resolve == nil || s.reader == nil || s.resolver == nil || s.threadWriter == nil {
		return ResolveResult{}, errors.New("pr: resolve-comments action is not configured")
	}
	pr, err := s.lookupResolvePR(ctx, prID)
	if err != nil {
		return ResolveResult{}, err
	}

	repo, ok := scmRepoForPR(pr)
	if !ok {
		return ResolveResult{}, fmt.Errorf("%w: pull request repository is unknown", ErrPRPreconditions)
	}
	ref := ports.SCMPRRef{Repo: repo, Number: pr.Number, URL: pr.URL}

	// Refresh the provider view before mutating anything. This both supplies the
	// resolve-all set and confirms that the tracked number still exists remotely.
	review, err := s.reader.FetchReviewThreads(ctx, ref)
	if err != nil {
		if errors.Is(err, ports.ErrSCMNotFound) {
			return ResolveResult{}, fmt.Errorf("%w: %w", ErrPRNotFound, err)
		}
		return ResolveResult{}, fmt.Errorf("refresh pull request reviews before resolving comments: %w", err)
	}
	if review.Partial && len(commentIDs) == 0 {
		return ResolveResult{}, fmt.Errorf("%w: review thread listing is incomplete; provide an explicit thread or comment id", ErrPRPreconditions)
	}

	threadIDs, err := requestedThreadIDs(review, commentIDs)
	if err != nil {
		return ResolveResult{}, err
	}
	if len(commentIDs) == 0 {
		threadIDs = make([]string, 0, len(review.Threads))
		for _, thread := range review.Threads {
			if thread.Resolved {
				continue
			}
			if id := strings.TrimSpace(thread.ID); id != "" {
				threadIDs = append(threadIDs, id)
			}
		}
		threadIDs = normalizeThreadIDs(threadIDs)
	}
	if len(threadIDs) == 0 {
		return ResolveResult{}, ErrNothingToResolve
	}

	resolved := 0
	for _, id := range threadIDs {
		if err := s.resolver.ResolveReviewThread(ctx, ports.SCMReviewResolveRequest{PR: ref, ThreadID: id}); err != nil {
			mapped := mapResolveError(err)
			return ResolveResult{Resolved: resolved}, mapped
		}
		if err := s.threadWriter.MarkPRReviewThreadResolved(ctx, pr.URL, id); err != nil {
			return ResolveResult{Resolved: resolved}, fmt.Errorf("persist resolved review thread %q: %w", id, err)
		}
		resolved++
	}
	return ResolveResult{Resolved: resolved}, nil
}

func (s *ActionService) lookupResolvePR(ctx context.Context, prID string) (domain.PullRequest, error) {
	number, err := parsePRNumber(strings.TrimSpace(prID))
	if err != nil {
		return domain.PullRequest{}, fmt.Errorf("%w: invalid pull request identity", ErrInvalidPR)
	}
	return s.lookupPRByNumber(ctx, number)
}

func (s *ActionService) lookupPRByNumber(ctx context.Context, number int) (domain.PullRequest, error) {
	pr, ok, err := s.resolve.GetPRByNumber(ctx, number)
	if err != nil {
		return domain.PullRequest{}, fmt.Errorf("load pull request: %w", err)
	}
	if counter, ok := s.resolve.(resolveNumberCounter); ok {
		active, err := counter.CountActivePRsByNumber(ctx, number)
		if err != nil {
			return domain.PullRequest{}, fmt.Errorf("check pull request identity: %w", err)
		}
		if active > 1 {
			return domain.PullRequest{}, fmt.Errorf("%w: pull request number %d is tracked in multiple active repositories", ErrPRPreconditions, number)
		}
	}
	if !ok {
		return domain.PullRequest{}, ErrPRNotFound
	}
	return pr, nil
}

func normalizeThreadIDs(ids []string) []string {
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, exists := seen[id]; exists {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

// requestedThreadIDs validates explicit IDs against the provider observation
// and maps documented comment IDs to their owning thread IDs.
func requestedThreadIDs(review ports.SCMReviewObservation, commentIDs []string) ([]string, error) {
	if len(commentIDs) == 0 {
		return nil, nil
	}
	threadIDs := make(map[string]struct{}, len(review.Threads))
	commentToThread := make(map[string]string)
	for _, thread := range review.Threads {
		threadID := strings.TrimSpace(thread.ID)
		if threadID == "" {
			continue
		}
		threadIDs[threadID] = struct{}{}
		for _, comment := range thread.Comments {
			if commentID := strings.TrimSpace(comment.ID); commentID != "" {
				commentToThread[commentID] = threadID
			}
		}
	}

	requested := normalizeThreadIDs(commentIDs)
	out := make([]string, 0, len(requested))
	for _, id := range requested {
		if _, ok := threadIDs[id]; ok {
			out = append(out, id)
			continue
		}
		if threadID, ok := commentToThread[id]; ok {
			out = append(out, threadID)
			continue
		}
		return nil, fmt.Errorf("%w: review thread or comment %q is not part of pull request", ErrPRPreconditions, id)
	}
	return normalizeThreadIDs(out), nil
}

func mapResolveError(err error) error {
	if errors.Is(err, ports.ErrSCMNotFound) {
		return fmt.Errorf("%w: %w", ErrPRNotFound, err)
	}
	return fmt.Errorf("resolve review thread: %w", err)
}

// Passport resolves by URL and number together. No live refresh, mutation,
// model inference or authorization decision belongs to this read.
func (s *ActionService) Passport(ctx context.Context, prID, prURL string) (domain.PRPassport, error) {
	number, err := parsePRNumber(prID)
	if err != nil || prURL == "" {
		return domain.PRPassport{}, ErrInvalidPR
	}
	reader, ok := s.store.(interface {
		PRPassport(context.Context, string, int) (domain.PRPassport, bool, error)
	})
	if !ok {
		return domain.PRPassport{}, ErrUnsupported
	}
	report, found, err := reader.PRPassport(ctx, prURL, number)
	if err != nil {
		return domain.PRPassport{}, err
	}
	if !found {
		return domain.PRPassport{}, ErrPRNotFound
	}
	if !gitSHAPattern.MatchString(report.HeadSHA) {
		return domain.PRPassport{}, ErrPRPreconditions
	}
	for i, review := range report.Reviews {
		report.Reviews[i].MatchesHead = strings.EqualFold(review.TargetSHA, report.HeadSHA)
	}
	return report, nil
}
