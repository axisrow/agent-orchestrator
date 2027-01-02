package ports

import (
	"context"
	"errors"
)

// ErrSCMHeadChanged indicates that the pull request advanced beyond the head
// SHA supplied with the mutation.
var ErrSCMHeadChanged = errors.New("scm: pull request head changed")

// ErrSCMNotMergeable indicates that the provider rejected the pull request's
// current mergeability state.
var ErrSCMNotMergeable = errors.New("scm: pull request not mergeable")

// ErrSCMUnsupported indicates that the configured SCM provider does not support
// the requested mutation.
var ErrSCMUnsupported = errors.New("scm: unsupported operation")

// ErrSCMRejected indicates that the provider refused a well-formed mutation,
// for example an invalid base change or a validation failure.
var ErrSCMRejected = errors.New("scm: provider rejected mutation")

// ErrSCMAuthRequired and ErrSCMAccessDenied distinguish a missing login from
// a signed-in account that cannot access the requested resource.
var (
	ErrSCMAuthRequired = errors.New("SCM sign-in required")
	ErrSCMAccessDenied = errors.New("SCM access denied")
)

// SCMMergeMethod identifies the provider merge strategy.
type SCMMergeMethod string

// SCMMergeSquash requests a squash merge from the provider.
const SCMMergeSquash SCMMergeMethod = "squash"

// SCMMergeRequest uses ExpectedHeadSHA as a compare-and-swap guard. Provider
// implementations must reject the mutation if the live head has advanced.
type SCMMergeRequest struct {
	PR              SCMPRRef
	ExpectedHeadSHA string
	Method          SCMMergeMethod
}

// SCMMergeResult reports the provider's resulting merge commit.
type SCMMergeResult struct {
	MergeCommitSHA string
}

// MergeInitiator classifies who drove an observed PR merge, for the merge
// notice the orchestrator receives (fork issue #243). Only AO's own merge API
// marks its context; every other path — the SCM observer seeing a merge made
// in the GitHub UI, via gh CLI, or by auto-merge — reads as outside.
type MergeInitiator string

// MergeInitiatorAO marks a merge initiated through AO's merge API by the user.
const MergeInitiatorAO MergeInitiator = "ao"

type mergeInitiatorKey struct{}

// WithMergeInitiator annotates a service-call context with the merge
// initiator, so lifecycle can attribute the merge notice without widening the
// SCM observation DTO for a fact the provider does not report.
func WithMergeInitiator(ctx context.Context, initiator MergeInitiator) context.Context {
	return context.WithValue(ctx, mergeInitiatorKey{}, initiator)
}

// MergeInitiatorFromContext reads the merge initiator back. The zero value
// means the merge did not originate from AO's API.
func MergeInitiatorFromContext(ctx context.Context) MergeInitiator {
	initiator, _ := ctx.Value(mergeInitiatorKey{}).(MergeInitiator)
	return initiator
}

// SCMMerger mutates pull requests through an SCM provider.
type SCMMerger interface {
	MergePullRequest(ctx context.Context, request SCMMergeRequest) (SCMMergeResult, error)
}

// SCMReviewRequest asks the provider to request another review from Reviewer.
type SCMReviewRequest struct {
	PR       SCMPRRef
	Reviewer string
}

// SCMReviewRequester mutates pull-request review requests through an SCM provider.
type SCMReviewRequester interface {
	RequestReview(ctx context.Context, request SCMReviewRequest) error
}

// SCMReviewResolveRequest asks the provider to resolve one review thread.
type SCMReviewResolveRequest struct {
	PR       SCMPRRef
	ThreadID string
}

// SCMReviewResolver resolves pull-request review threads through an SCM provider.
type SCMReviewResolver interface {
	ResolveReviewThread(ctx context.Context, request SCMReviewResolveRequest) error
}

// SCMReviewComment is one inline comment of a daemon-published review.
type SCMReviewComment struct {
	Path string
	Line int
	Body string
}

// SCMReviewPublishRequest is one review the daemon publishes: a summary body
// plus optional inline comments, anchored at CommitSHA (empty = the PR's
// current head). Event is the provider review event ("APPROVE",
// "REQUEST_CHANGES", or "COMMENT"); providers default it to "COMMENT" when
// empty.
type SCMReviewPublishRequest struct {
	PR        SCMPRRef
	CommitSHA string
	Event     string
	Body      string
	Comments  []SCMReviewComment
	// ConversationComment posts only Body to the PR discussion. It never
	// submits a formal review, even a review with the COMMENT event.
	ConversationComment bool
}

// SCMReviewPublishResult reports either a review with its provider state
// or a conversation comment with only CommentID and HTMLURL.
type SCMReviewPublishResult struct {
	ReviewID  string
	CommentID string
	HTMLURL   string
	State     string
}

// SCMReviewPublisher publishes pull-request reviews through an SCM provider.
// AO owns publication since #5701: reviewers submit to AO and never post to
// the provider themselves.
type SCMReviewPublisher interface {
	PublishReview(ctx context.Context, request SCMReviewPublishRequest) (SCMReviewPublishResult, error)
}

// SCMReviewPublicationLookup carries what a publication lookup matches
// against. BodyMarker is the invisible run marker the daemon embeds in every
// publication body — its presence proves the publication is AO's own. Body is
// the run's saved review text, so a manual fallback comment an operator pasted
// onto the PR (fork issue #407) is recognized too, even though it carries no
// marker.
type SCMReviewPublicationLookup struct {
	BodyMarker string
	Body       string
	// OwnCommentOnly requires the exact saved body and the authenticated
	// publisher in the PR discussion. A pasted marker is insufficient.
	OwnCommentOnly bool
}

// SCMReviewPublicationMatch describes the publication a lookup found. For a
// review it is the provider's own result shape. Comment reports the match is a
// PR conversation comment. Manual or automatic, it proves the
// verdict is visible on the provider but is not an approval, so recovery must
// surface it without republishing and without counting it as one.
type SCMReviewPublicationMatch struct {
	ReviewID string
	HTMLURL  string
	State    string
	Comment  bool
}

// SCMReviewPublicationFinder locates a publication the daemon previously made
// (or an operator made by hand), by the marker the service embeds in the
// publication body and by the saved review text. It is the recovery path
// for publications whose outcome was recorded as uncertain or interrupted: a
// found review proves the publication happened. The capability is optional —
// providers that cannot search published reviews do not implement it, and the
// service falls back to keeping the run's outcome unknown.
type SCMReviewPublicationFinder interface {
	FindPublishedReview(ctx context.Context, ref SCMPRRef, lookup SCMReviewPublicationLookup) (SCMReviewPublicationMatch, bool, error)
}

// SCMBaseChanger retargets a pull request onto another base branch through an
// SCM provider, the provider's own update of the base reference.
type SCMBaseChanger interface {
	// ChangePullRequestBase points PR's base at base and confirms the provider
	// took it. Providers return ErrSCMRejected when they refuse the change.
	ChangePullRequestBase(ctx context.Context, pr SCMPRRef, base string) error
}

// SCMRepoReader reads repository-level facts through an SCM provider.
type SCMRepoReader interface {
	// DefaultBranch returns the repository's default branch name.
	DefaultBranch(ctx context.Context, repo SCMRepo) (string, error)
}

// SCMBaseBranchPRLister lists open pull requests by the branch they target, so
// the pull requests stacked on a merged branch can be found again. Providers
// return an empty list, not an error, when nothing targets the branch.
type SCMBaseBranchPRLister interface {
	// FindOpenPRsByBaseBranch returns the open pull requests whose base is
	// branch in the repository itself; pull requests from forks are not listed.
	FindOpenPRsByBaseBranch(ctx context.Context, repo SCMRepo, base string) ([]SCMPRRef, error)
}

// SCMReadyMarker marks a draft ready for review after checking the displayed head.
type SCMReadyMarker interface {
	MarkPullRequestReadyForReview(ctx context.Context, pr SCMPRRef, expectedHead string) error
}

// SCMReviewSource supplies a read-only snapshot for a checkout-free review.
type SCMReviewSource interface {
	ReviewTarget(context.Context, SCMPRRef) (SCMPRObservation, error)
	ReviewPatch(context.Context, SCMPRRef, string, string) (string, error)
}
