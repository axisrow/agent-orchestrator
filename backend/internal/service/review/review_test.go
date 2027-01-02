package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
)

type fakeStore struct {
	mu                      sync.Mutex
	run                     domain.ReviewRun
	ok                      bool
	review                  domain.Review
	reviewOK                bool
	batchRuns               []domain.ReviewRun
	prs                     []domain.PullRequest
	prReviews               map[string][]domain.PullRequestReview
	prComments              map[string][]domain.PullRequestComment
	sessionAutoInjectReview *bool
	autoInjectSets          []bool
	sessionMissing          bool
	sessionTerminated       bool
	getRunErr               error
	getRunCalls             int

	updateCalls        int
	activityUpdates    int
	markCalls          int
	markedIDs          []string
	resolvedCommentIDs []string
	publishCalls       int
	publishStates      []domain.ReviewRunPublishState
	// recoveryRuns backs ListReviewRunsForPublicationRecovery: the runs the
	// startup sweep is offered, kept separate from run so existing scenarios
	// are untouched.
	recoveryRuns []domain.ReviewRun
}

type fakeNotificationSink struct {
	intents []ports.NotificationIntent
}

func (f *fakeNotificationSink) Notify(_ context.Context, intent ports.NotificationIntent) error {
	f.intents = append(f.intents, intent)
	return nil
}

func (f *fakeStore) GetReviewByID(_ context.Context, id string) (domain.Review, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.reviewOK && f.review.ID == id {
		return f.review, true, nil
	}
	return domain.Review{}, false, nil
}

func (f *fakeStore) StartReviewRun(_ context.Context, runID, reviewID string, worker domain.SessionID, launchID string) (bool, error) {
	return runID == f.run.ID && reviewID == f.run.ReviewID && worker == f.run.SessionID && launchID == f.review.ReviewerLaunchID, nil
}

func (f *fakeStore) UpdateReviewActivity(_ context.Context, id string, state domain.ActivityState, agentSessionID, launchID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if !f.reviewOK || f.review.ID != id {
		return false, nil
	}
	switch {
	case f.review.ReviewerLaunchID != "" && launchID != f.review.ReviewerLaunchID:
		return false, nil
	case f.review.ReviewerLaunchID == "" && launchID != "":
		return false, nil
	}
	f.activityUpdates++
	if agentSessionID != "" {
		f.review.AgentSessionID = agentSessionID
	}
	if state != "" {
		f.review.ReviewerActivityState = state
	}
	if launchID != "" {
		f.review.ReviewerLaunchID = launchID
	}
	return true, nil
}

func (f *fakeStore) GetReviewRun(_ context.Context, id string) (domain.ReviewRun, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.getRunCalls++
	// getRunErr fails every read after the first: submitOne's entry read must
	// succeed while publishOne's locked re-read sees the store failure.
	if f.getRunErr != nil && f.getRunCalls > 1 {
		return domain.ReviewRun{}, false, f.getRunErr
	}
	for _, run := range f.batchRuns {
		if run.ID == id {
			return run, true, nil
		}
	}
	if f.ok && f.run.ID == id {
		return f.run, true, nil
	}
	return domain.ReviewRun{}, false, nil
}

func (f *fakeStore) GetSession(_ context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.sessionMissing {
		return domain.SessionRecord{}, false, nil
	}
	enabled := true
	if f.sessionAutoInjectReview != nil {
		enabled = *f.sessionAutoInjectReview
	}
	return domain.SessionRecord{ID: id, AutoInjectReview: enabled, IsTerminated: f.sessionTerminated}, true, nil
}

func (f *fakeStore) SetSessionAutoInjectReview(_ context.Context, _ domain.SessionID, autoInject bool, _ time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.autoInjectSets = append(f.autoInjectSets, autoInject)
	f.sessionAutoInjectReview = &autoInject
	return true, nil
}

func (f *fakeStore) UpdateReviewRunResult(_ context.Context, id string, status domain.ReviewRunStatus, verdict domain.ReviewVerdict, body, findingsJSON, githubReviewID string, autoInjectReview bool) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.batchRuns {
		if f.batchRuns[i].ID == id {
			if f.batchRuns[i].Status != domain.ReviewRunRunning {
				return false, nil
			}
			f.updateCalls++
			f.batchRuns[i].Status = status
			f.batchRuns[i].Verdict = verdict
			f.batchRuns[i].Body = body
			f.batchRuns[i].GithubReviewID = githubReviewID
			f.batchRuns[i].AutoInjectReview = autoInjectReview
			if err := json.Unmarshal([]byte(findingsJSON), &f.batchRuns[i].Findings); err != nil {
				f.batchRuns[i].Findings = nil
			}
			if f.run.ID == id {
				f.run = f.batchRuns[i]
			}
			return true, nil
		}
	}
	if f.run.Status != domain.ReviewRunRunning {
		return false, nil
	}
	f.updateCalls++
	f.run.Status = status
	f.run.Verdict = verdict
	f.run.Body = body
	f.run.GithubReviewID = githubReviewID
	f.run.AutoInjectReview = autoInjectReview
	if err := json.Unmarshal([]byte(findingsJSON), &f.run.Findings); err != nil {
		f.run.Findings = nil
	}
	return true, nil
}

func (f *fakeStore) UpdateReviewRunPublication(_ context.Context, id string, state domain.ReviewRunPublishState, githubReviewID, githubReviewState, publishError string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishCalls++
	f.publishStates = append(f.publishStates, state)
	apply := func(run *domain.ReviewRun) {
		if run.ID != id {
			return
		}
		run.PublishState = state
		run.PublishError = publishError
		if githubReviewID != "" {
			run.GithubReviewID = githubReviewID
		}
		if domain.GithubReviewState(githubReviewState).Valid() {
			run.GithubReviewState = domain.GithubReviewState(githubReviewState)
		}
	}
	apply(&f.run)
	for i := range f.batchRuns {
		apply(&f.batchRuns[i])
	}
	return true, nil
}

func (f *fakeStore) IncrementReviewRunPublishAttempts(_ context.Context, id string) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	apply := func(run *domain.ReviewRun) {
		if run.ID != id {
			return
		}
		run.PublishAttempts++
	}
	apply(&f.run)
	for i := range f.batchRuns {
		apply(&f.batchRuns[i])
	}
	for i := range f.recoveryRuns {
		apply(&f.recoveryRuns[i])
	}
	if f.run.ID == id {
		return f.run.PublishAttempts, nil
	}
	for i := range f.batchRuns {
		if f.batchRuns[i].ID == id {
			return f.batchRuns[i].PublishAttempts, nil
		}
	}
	for i := range f.recoveryRuns {
		if f.recoveryRuns[i].ID == id {
			return f.recoveryRuns[i].PublishAttempts, nil
		}
	}
	return 0, fmt.Errorf("review run %q is not tracked", id)
}

func (f *fakeStore) ListReviewRunsForPublicationRecovery(_ context.Context) ([]domain.ReviewRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]domain.ReviewRun, 0, len(f.recoveryRuns))
	for _, run := range f.recoveryRuns {
		if run.Status != domain.ReviewRunComplete || run.Verdict == domain.VerdictNone {
			continue
		}
		if run.PublishState != domain.ReviewPublishUncertain && run.PublishState != domain.ReviewPublishPublishing {
			continue
		}
		out = append(out, run)
	}
	return out, nil
}

// deliveryRuns backs ListReviewRunsForDelivery: the runs the retry pass is
// offered, mirroring the SQL filter (complete, verdict saved, no delivery
// stamp, auto-inject on).
func (f *fakeStore) ListReviewRunsForDelivery(_ context.Context) ([]domain.ReviewRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]domain.ReviewRun, 0, len(f.batchRuns))
	for _, run := range f.batchRuns {
		if run.Status != domain.ReviewRunComplete || run.Verdict == domain.VerdictNone ||
			run.DeliveredAt != nil || !run.AutoInjectReview {
			continue
		}
		out = append(out, run)
	}
	if f.run.Status == domain.ReviewRunComplete && f.run.Verdict != domain.VerdictNone &&
		f.run.DeliveredAt == nil && f.run.AutoInjectReview {
		out = append(out, f.run)
	}
	return out, nil
}

func (f *fakeStore) MarkReviewRunDelivered(_ context.Context, id string, deliveredAt time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.markCalls++
	f.markedIDs = append(f.markedIDs, id)
	if f.run.ID == id && f.run.Status == domain.ReviewRunComplete && f.run.DeliveredAt == nil {
		f.run.Status = domain.ReviewRunDelivered
		f.run.DeliveredAt = &deliveredAt
	}
	for i := range f.batchRuns {
		if f.batchRuns[i].ID == id && f.batchRuns[i].Status == domain.ReviewRunComplete && f.batchRuns[i].DeliveredAt == nil {
			f.batchRuns[i].Status = domain.ReviewRunDelivered
			f.batchRuns[i].DeliveredAt = &deliveredAt
			return true, nil
		}
	}
	if f.run.ID != id || f.run.Status != domain.ReviewRunDelivered {
		return false, nil
	}
	return true, nil
}

func (f *fakeStore) ListReviewRunsByBatch(context.Context, domain.SessionID, string) ([]domain.ReviewRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]domain.ReviewRun(nil), f.batchRuns...)
	return out, nil
}

func (f *fakeStore) ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]domain.PullRequest(nil), f.prs...)
	return out, nil
}

func (f *fakeStore) ListPRReviews(_ context.Context, prURL string) ([]domain.PullRequestReview, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]domain.PullRequestReview(nil), f.prReviews[prURL]...)
	return out, nil
}

func (f *fakeStore) ListPRComments(_ context.Context, prURL string) ([]domain.PullRequestComment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]domain.PullRequestComment(nil), f.prComments[prURL]...)
	return out, nil
}

func (f *fakeStore) MarkPRCommentResolved(_ context.Context, prURL, commentID string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resolvedCommentIDs = append(f.resolvedCommentIDs, commentID)
	comments := f.prComments[prURL]
	for i := range comments {
		if comments[i].ID == commentID {
			comments[i].Resolved = true
			f.prComments[prURL] = comments
			return true, nil
		}
	}
	return false, nil
}

type fakeReviewResolver struct {
	request ports.SCMReviewResolveRequest
	err     error
}

func (f *fakeReviewResolver) ResolveReviewThread(_ context.Context, request ports.SCMReviewResolveRequest) error {
	f.request = request
	return f.err
}

type fakeReviewRequester struct {
	request ports.SCMReviewRequest
	err     error
}

func (f *fakeReviewRequester) RequestReview(_ context.Context, request ports.SCMReviewRequest) error {
	f.request = request
	return f.err
}

func TestResolveReviewCommentResolvesTrackedThread(t *testing.T) {
	prURL := "https://github.com/acme/widget/pull/7"
	commentURL := "https://github.com/acme/widget/pull/7#discussion_r1"
	store := &fakeStore{
		prs: []domain.PullRequest{{URL: prURL, Number: 7, Provider: "github", Repo: "acme/widget"}},
		prComments: map[string][]domain.PullRequestComment{
			prURL: {{ThreadID: "thread-1", ID: "comment-1", URL: commentURL}},
		},
	}
	resolver := &fakeReviewResolver{}
	svc := New(nil, store, WithReviewResolver(resolver))

	if err := svc.ResolveReviewComment(context.Background(), "mer-1", prURL, commentURL); err != nil {
		t.Fatal(err)
	}
	if resolver.request.ThreadID != "thread-1" || resolver.request.PR.Number != 7 {
		t.Fatalf("request = %#v", resolver.request)
	}
	if got := store.resolvedCommentIDs; len(got) != 1 || got[0] != "comment-1" {
		t.Fatalf("resolved comment ids = %#v", got)
	}
	if !store.prComments[prURL][0].Resolved {
		t.Fatalf("comment was not marked resolved: %#v", store.prComments[prURL][0])
	}
}

func TestResolveReviewCommentDoesNotPersistWhenProviderFails(t *testing.T) {
	prURL := "https://github.com/acme/widget/pull/7"
	commentURL := "https://github.com/acme/widget/pull/7#discussion_r1"
	store := &fakeStore{
		prs: []domain.PullRequest{{URL: prURL, Number: 7, Provider: "github", Repo: "acme/widget"}},
		prComments: map[string][]domain.PullRequestComment{
			prURL: {{ThreadID: "thread-1", ID: "comment-1", URL: commentURL}},
		},
	}
	resolver := &fakeReviewResolver{err: errors.New("provider down")}
	svc := New(nil, store, WithReviewResolver(resolver))

	if err := svc.ResolveReviewComment(context.Background(), "mer-1", prURL, commentURL); err == nil {
		t.Fatal("ResolveReviewComment error = nil, want provider failure")
	}
	if len(store.resolvedCommentIDs) != 0 {
		t.Fatalf("resolved comment ids = %#v, want none", store.resolvedCommentIDs)
	}
	if store.prComments[prURL][0].Resolved {
		t.Fatalf("comment was marked resolved after provider failure")
	}
}

func TestRequestRereviewRequestsReviewerForTrackedPR(t *testing.T) {
	prURL := "https://github.com/acme/widget/pull/7"
	store := &fakeStore{
		prs: []domain.PullRequest{{
			URL:      prURL,
			Number:   7,
			Provider: "github",
			Host:     "github.com",
			Repo:     "acme/widget",
		}},
		prReviews: map[string][]domain.PullRequestReview{
			prURL: {{Author: "prateek"}},
		},
	}
	requester := &fakeReviewRequester{}
	svc := New(nil, store, WithReviewRequester(requester))

	if err := svc.RequestRereview(context.Background(), "mer-1", prURL, "@prateek"); err != nil {
		t.Fatal(err)
	}
	if requester.request.Reviewer != "prateek" || requester.request.PR.Number != 7 || requester.request.PR.Repo.Owner != "acme" || requester.request.PR.Repo.Name != "widget" {
		t.Fatalf("request = %#v", requester.request)
	}
}

func TestRequestRereviewRejectsUnknownReviewer(t *testing.T) {
	prURL := "https://github.com/acme/widget/pull/7"
	store := &fakeStore{
		prs:       []domain.PullRequest{{URL: prURL, Number: 7, Provider: "github", Repo: "acme/widget"}},
		prReviews: map[string][]domain.PullRequestReview{prURL: {{Author: "someone-else"}}},
	}
	svc := New(nil, store, WithReviewRequester(&fakeReviewRequester{}))

	if err := svc.RequestRereview(context.Background(), "mer-1", prURL, "prateek"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("error = %v, want ErrInvalid", err)
	}
}

// fakePublisher records daemon-side publication calls.
type fakePublisher struct {
	calls  int
	last   ports.SCMReviewPublishRequest
	events []string
	result ports.SCMReviewPublishResult
	err    error
	// failEvents definitively rejects the attempt whose request carries the
	// event key — the shape GitHub produces when it refuses a verdict event on
	// the PR author's own account.
	failEvents map[string]error
	// failWhenComments definitively rejects any attempt carrying inline
	// comments — the shape of GitHub's 422 for an anchor outside the reviewed
	// diff, where reposting the same comments cannot succeed (issue #221).
	failWhenComments error
	// failWhenNoComments definitively rejects body-only attempts, completing
	// the all-rungs-rejected shape.
	failWhenNoComments error
}

func (p *fakePublisher) PublishReview(_ context.Context, request ports.SCMReviewPublishRequest) (ports.SCMReviewPublishResult, error) {
	p.calls++
	p.last = request
	p.events = append(p.events, request.Event)
	if err, ok := p.failEvents[request.Event]; ok {
		return ports.SCMReviewPublishResult{}, err
	}
	if len(request.Comments) > 0 && p.failWhenComments != nil {
		return ports.SCMReviewPublishResult{}, p.failWhenComments
	}
	if len(request.Comments) == 0 && p.failWhenNoComments != nil {
		return ports.SCMReviewPublishResult{}, p.failWhenNoComments
	}
	if p.err != nil {
		return ports.SCMReviewPublishResult{}, p.err
	}
	if p.result.ReviewID == "" && p.result.HTMLURL == "" {
		return ports.SCMReviewPublishResult{ReviewID: "gh-review-42"}, nil
	}
	return p.result, nil
}

// lookupPublisher layers the publication-lookup capability onto fakePublisher
// so reconciliation tests control what the provider reports about a prior
// attempt. Publishers without this type keep exercising the fallback path.
type lookupPublisher struct {
	*fakePublisher
	result     ports.SCMReviewPublicationMatch
	found      bool
	err        error
	calls      int
	lastLookup ports.SCMReviewPublicationLookup
}

func (p *lookupPublisher) FindPublishedReview(_ context.Context, _ ports.SCMPRRef, lookup ports.SCMReviewPublicationLookup) (ports.SCMReviewPublicationMatch, bool, error) {
	p.calls++
	p.lastLookup = lookup
	return p.result, p.found, p.err
}

type fakeReducer struct {
	outcome    lifecycle.ReviewDeliveryOutcome
	err        error
	batchCalls int
	gotBatchID string
	gotBatch   []lifecycle.ReviewResult
}

func (f *fakeReducer) ApplyReviewBatch(_ context.Context, _ domain.SessionID, batchID string, results []lifecycle.ReviewResult) (lifecycle.ReviewDeliveryOutcome, error) {
	f.batchCalls++
	f.gotBatchID = batchID
	f.gotBatch = append([]lifecycle.ReviewResult(nil), results...)
	return f.outcome, f.err
}

func TestSubmitPersistsThenAppliesThenStampsDelivered(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	st := &fakeStore{
		ok:  true,
		run: domain.ReviewRun{ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
		prs: []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}},
	}
	reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithClock(func() time.Time { return now }))

	run, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if st.updateCalls != 1 || reducer.batchCalls != 1 || st.markCalls != 1 {
		t.Fatalf("calls update/reducer/mark = %d/%d/%d", st.updateCalls, reducer.batchCalls, st.markCalls)
	}
	if reducer.gotBatch[0].Verdict != domain.VerdictChangesRequested || reducer.gotBatch[0].Body != "fix it" {
		t.Fatalf("reducer saw wrong result: %+v", reducer.gotBatch)
	}
	if run.Status != domain.ReviewRunDelivered || run.DeliveredAt == nil || !run.DeliveredAt.Equal(now) {
		t.Fatalf("run not stamped delivered: %+v", run)
	}
}

func TestApplyReviewActivitySignalPersistsNativeReviewerSessionID(t *testing.T) {
	st := &fakeStore{
		reviewOK: true,
		review:   domain.Review{ID: "review-1", SessionID: "worker-1", Harness: domain.ReviewerOpenCodeV2, AgentSessionID: "old-native"},
	}
	svc := New(nil, st)

	if err := svc.ApplyReviewActivitySignal(context.Background(), "review-1", ActivitySignal{
		Event:          "session-start",
		AgentSessionID: "opencode-native-2",
	}); err != nil {
		t.Fatalf("ApplyReviewActivitySignal: %v", err)
	}
	if st.activityUpdates != 1 || st.review.AgentSessionID != "opencode-native-2" {
		t.Fatalf("activity update calls=%d review=%+v", st.activityUpdates, st.review)
	}
	if st.review.SessionID != "worker-1" {
		t.Fatalf("worker session id changed: %+v", st.review)
	}
}

func TestApplyReviewActivitySignalPersistsReviewerActivityState(t *testing.T) {
	st := &fakeStore{
		reviewOK: true,
		review:   domain.Review{ID: "review-1", SessionID: "worker-1", Harness: domain.ReviewerOpenCodeV2},
	}
	svc := New(nil, st)

	if err := svc.ApplyReviewActivitySignal(context.Background(), "review-1", ActivitySignal{
		Event: "stop",
		State: domain.ActivityIdle,
	}); err != nil {
		t.Fatalf("ApplyReviewActivitySignal: %v", err)
	}
	if st.activityUpdates != 1 || st.review.ReviewerActivityState != domain.ActivityIdle {
		t.Fatalf("activity update calls=%d review=%+v", st.activityUpdates, st.review)
	}
}

func TestApplyReviewActivitySignalIgnoresStaleLaunchGeneration(t *testing.T) {
	st := &fakeStore{
		reviewOK: true,
		review: domain.Review{
			ID:                    "review-1",
			SessionID:             "worker-1",
			Harness:               domain.ReviewerOpenCodeV2,
			ReviewerLaunchID:      "launch-current",
			ReviewerActivityState: domain.ActivityActive,
		},
	}
	svc := New(nil, st)

	if err := svc.ApplyReviewActivitySignal(context.Background(), "review-1", ActivitySignal{
		Event:    "stop",
		State:    domain.ActivityIdle,
		LaunchID: "launch-stale",
	}); err != nil {
		t.Fatalf("ApplyReviewActivitySignal stale generation: %v", err)
	}
	if st.activityUpdates != 0 {
		t.Fatalf("stale generation performed update calls=%d review=%+v", st.activityUpdates, st.review)
	}
	if st.review.ReviewerActivityState != domain.ActivityActive || st.review.ReviewerLaunchID != "launch-current" {
		t.Fatalf("stale generation changed persisted review = %+v", st.review)
	}
}

func TestApplyReviewActivitySignalIgnoresMissingLaunchIDAfterGenerationClaimed(t *testing.T) {
	st := &fakeStore{
		reviewOK: true,
		review: domain.Review{
			ID:                    "review-1",
			SessionID:             "worker-1",
			Harness:               domain.ReviewerOpenCodeV2,
			ReviewerLaunchID:      "launch-current",
			ReviewerActivityState: domain.ActivityActive,
			AgentSessionID:        "native-current",
		},
	}
	svc := New(nil, st)

	if err := svc.ApplyReviewActivitySignal(context.Background(), "review-1", ActivitySignal{
		Event:          "session-start",
		AgentSessionID: "legacy-native",
	}); err != nil {
		t.Fatalf("ApplyReviewActivitySignal missing launch id: %v", err)
	}
	if st.activityUpdates != 0 {
		t.Fatalf("missing launch id performed update calls=%d review=%+v", st.activityUpdates, st.review)
	}
	if st.review.ReviewerActivityState != domain.ActivityActive || st.review.ReviewerLaunchID != "launch-current" || st.review.AgentSessionID != "native-current" {
		t.Fatalf("missing launch id changed persisted review = %+v", st.review)
	}
}

func TestApplyReviewActivitySignalRequiresExistingReviewSession(t *testing.T) {
	svc := New(nil, &fakeStore{})

	err := svc.ApplyReviewActivitySignal(context.Background(), "missing-review", ActivitySignal{AgentSessionID: "native-1"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
}

func TestSubmitSnapshotsDisabledPolicyAndNeverDeliversOnRetry(t *testing.T) {
	disabled := false
	st := &fakeStore{
		ok:                      true,
		sessionAutoInjectReview: &disabled,
		run: domain.ReviewRun{
			ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning,
		},
		prs: []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}},
	}
	reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
	svc := New(nil, st, WithLifecycleReducer(reducer))

	run, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != domain.ReviewRunComplete || run.AutoInjectReview || reducer.batchCalls != 0 || st.markCalls != 0 {
		t.Fatalf("disabled review = %+v reducerCalls=%d markCalls=%d", run, reducer.batchCalls, st.markCalls)
	}

	enabled := true
	st.sessionAutoInjectReview = &enabled
	run, err = svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != domain.ReviewRunComplete || run.AutoInjectReview || reducer.batchCalls != 0 || st.markCalls != 0 {
		t.Fatalf("retry rewrote or delivered disabled review = %+v reducerCalls=%d markCalls=%d", run, reducer.batchCalls, st.markCalls)
	}
}

func TestSubmitEmitsIdempotentReviewResultNotification(t *testing.T) {
	st := &fakeStore{
		ok:  true,
		run: domain.ReviewRun{ID: "run-1", SessionID: "mer-1", PRURL: "https://github.com/acme/app/pull/42", Status: domain.ReviewRunRunning},
		prs: []domain.PullRequest{{URL: "https://github.com/acme/app/pull/42", Number: 42, Title: "Fix checkout"}},
	}
	sink := &fakeNotificationSink{}
	svc := New(nil, st, WithNotificationSink(sink))

	for range 2 {
		if _, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictApproved, "looks good", nil); err != nil {
			t.Fatalf("Submit: %v", err)
		}
	}
	if len(sink.intents) != 2 {
		t.Fatalf("notification attempts = %d, want 2 so durable source-key dedupe can recover retries", len(sink.intents))
	}
	for _, intent := range sink.intents {
		if intent.Type != domain.NotificationReviewCompleted || intent.SourceKey != "review_run:run-1" || intent.PRNumber != 42 || intent.PRTitle != "Fix checkout" {
			t.Fatalf("notification intent = %+v", intent)
		}
	}
}

func TestSubmitEmitsChangesRequestedNotification(t *testing.T) {
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-2", SessionID: "mer-1", PRURL: "https://github.com/acme/app/pull/43", Status: domain.ReviewRunRunning,
	}}
	sink := &fakeNotificationSink{}
	svc := New(nil, st, WithNotificationSink(sink))

	if _, err := svc.Submit(context.Background(), "mer-1", "run-2", domain.VerdictChangesRequested, "fix it", nil); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(sink.intents) != 1 || sink.intents[0].Type != domain.NotificationReviewChangesRequested {
		t.Fatalf("notification intents = %+v", sink.intents)
	}
}

func TestSubmitBatchRunDoesNotWaitForOtherRunningRuns(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	st := &fakeStore{
		ok:  true,
		run: domain.ReviewRun{ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
		batchRuns: []domain.ReviewRun{
			{ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
			{ID: "run-2", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr2", TargetSHA: "sha2", Status: domain.ReviewRunRunning},
		},
		prs: []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}, {URL: "pr2", HeadSHA: "sha2"}},
	}
	reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithClock(func() time.Time { return now }))

	run, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictChangesRequested, "fix pr1", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if run.Status != domain.ReviewRunDelivered || run.DeliveredAt == nil || !run.DeliveredAt.Equal(now) {
		t.Fatalf("first submit status = %+v, want delivered", run)
	}
	if reducer.batchCalls != 1 || len(reducer.gotBatch) != 1 || reducer.gotBatch[0].RunID != "run-1" || st.markCalls != 1 {
		t.Fatalf("submitted run should deliver independently: batchCalls=%d got=%+v markCalls=%d", reducer.batchCalls, reducer.gotBatch, st.markCalls)
	}
}

func TestSubmitManySendsCombinedChangesRequested(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	st := &fakeStore{
		ok: true,
		batchRuns: []domain.ReviewRun{
			{ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
			{ID: "run-2", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr2", TargetSHA: "sha2", Status: domain.ReviewRunRunning},
			{ID: "run-3", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr3", TargetSHA: "sha3", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved},
			{ID: "run-4", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr4", TargetSHA: "old", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, Body: "stale"},
			{ID: "run-5", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr5", TargetSHA: "sha5", Status: domain.ReviewRunFailed},
		},
		prs: []domain.PullRequest{
			{URL: "pr1", HeadSHA: "sha1"},
			{URL: "pr2", HeadSHA: "sha2"},
			{URL: "pr3", HeadSHA: "sha3"},
			{URL: "pr4", HeadSHA: "new"},
			{URL: "pr5", HeadSHA: "sha5"},
		},
	}
	reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithClock(func() time.Time { return now }))

	runs, err := svc.SubmitMany(context.Background(), "mer-1", []SubmittedReview{
		{RunID: "run-1", Verdict: domain.VerdictChangesRequested, Body: "fix pr1"},
		{RunID: "run-2", Verdict: domain.VerdictChangesRequested, Body: "fix pr2"},
		{RunID: "run-3", Verdict: domain.VerdictApproved},
	})
	if err != nil {
		t.Fatalf("SubmitMany: %v", err)
	}
	if reducer.batchCalls != 1 || reducer.gotBatchID != "batch-1" {
		t.Fatalf("batch delivery calls/id = %d/%q", reducer.batchCalls, reducer.gotBatchID)
	}
	if len(reducer.gotBatch) != 2 || reducer.gotBatch[0].RunID != "run-1" || reducer.gotBatch[1].RunID != "run-2" {
		t.Fatalf("delivered batch = %+v, want run-1 and run-2 only", reducer.gotBatch)
	}
	if st.markCalls != 2 {
		t.Fatalf("markCalls = %d, want 2", st.markCalls)
	}
	if runs[0].Status != domain.ReviewRunDelivered || runs[0].DeliveredAt == nil || !runs[0].DeliveredAt.Equal(now) ||
		runs[1].Status != domain.ReviewRunDelivered || runs[1].DeliveredAt == nil || !runs[1].DeliveredAt.Equal(now) {
		t.Fatalf("submitted runs not stamped delivered: %+v", runs)
	}
}

func TestSubmitManySkipsSupersededRunAndDeliversSiblings(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	st := &fakeStore{
		ok: true,
		batchRuns: []domain.ReviewRun{
			{ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
			// A newer-commit trigger superseded run-2 while the reviewer was still
			// working on the original batch.
			{ID: "run-2", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr2", TargetSHA: "sha2", Status: domain.ReviewRunFailed},
		},
		prs: []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}, {URL: "pr2", HeadSHA: "sha2-new"}},
	}
	reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithClock(func() time.Time { return now }))

	runs, err := svc.SubmitMany(context.Background(), "mer-1", []SubmittedReview{
		{RunID: "run-1", Verdict: domain.VerdictChangesRequested, Body: "fix pr1"},
		{RunID: "run-2", Verdict: domain.VerdictChangesRequested, Body: "fix pr2"},
	})
	if err != nil {
		t.Fatalf("SubmitMany must deliver valid siblings when one run was superseded: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != "run-1" || runs[0].Status != domain.ReviewRunDelivered {
		t.Fatalf("want only run-1 delivered, got %+v", runs)
	}
	if reducer.batchCalls != 1 || len(reducer.gotBatch) != 1 || reducer.gotBatch[0].RunID != "run-1" {
		t.Fatalf("want run-1 delivered independently; batchCalls=%d got=%+v", reducer.batchCalls, reducer.gotBatch)
	}
}

func TestSubmitManyRejectsOnlySupersededRuns(t *testing.T) {
	st := &fakeStore{
		ok: true,
		batchRuns: []domain.ReviewRun{{
			ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunCancelled,
		}},
	}
	reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
	svc := New(nil, st, WithLifecycleReducer(reducer))

	if _, err := svc.SubmitMany(context.Background(), "mer-1", []SubmittedReview{{
		RunID: "run-1", Verdict: domain.VerdictApproved,
	}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	} else if !strings.Contains(err.Error(), "superseded: run-1") {
		t.Fatalf("err = %v, want rejected run id", err)
	}
	if reducer.batchCalls != 0 {
		t.Fatalf("only superseded runs must not trigger delivery: batchCalls=%d", reducer.batchCalls)
	}
}

func TestSubmitApprovedDeliversOnceThenStaysSilent(t *testing.T) {
	st := &fakeStore{
		ok:  true,
		run: domain.ReviewRun{ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
		prs: []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}},
	}
	reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithClock(func() time.Time { return time.Unix(100, 0).UTC() }))

	run, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictApproved, "ship it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if run.Status != domain.ReviewRunDelivered || run.DeliveredAt == nil || !run.DeliveredAt.Equal(time.Unix(100, 0).UTC()) {
		t.Fatalf("approved run not stamped delivered: %+v", run)
	}
	if reducer.batchCalls != 1 || st.markCalls != 1 {
		t.Fatalf("first approved submit must deliver exactly once: batchCalls=%d markCalls=%d", reducer.batchCalls, st.markCalls)
	}
	if len(reducer.gotBatch) != 1 || reducer.gotBatch[0].Verdict != domain.VerdictApproved || reducer.gotBatch[0].Body != "review approved: pr1, head sha1 up to date" {
		t.Fatalf("reducer saw wrong result: %+v", reducer.gotBatch)
	}

	// A replay of the delivered run must not emit a second feedback message.
	if _, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictApproved, "ship it", nil); err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	if reducer.batchCalls != 1 || st.markCalls != 1 {
		t.Fatalf("retry re-emitted: batchCalls=%d markCalls=%d", reducer.batchCalls, st.markCalls)
	}
}

func TestSubmitApprovedAutoInjectOffStaysSilent(t *testing.T) {
	disabled := false
	st := &fakeStore{
		ok:                      true,
		sessionAutoInjectReview: &disabled,
		run:                     domain.ReviewRun{ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
		prs:                     []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}},
	}
	reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
	svc := New(nil, st, WithLifecycleReducer(reducer))

	run, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictApproved, "ship it", nil)
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != domain.ReviewRunComplete || run.AutoInjectReview || reducer.batchCalls != 0 || st.markCalls != 0 {
		t.Fatalf("disabled approved review = %+v reducerCalls=%d markCalls=%d", run, reducer.batchCalls, st.markCalls)
	}
}

func TestSubmitDeliveryFailureLeavesCompletedUndeliveredForRetry(t *testing.T) {
	sendErr := errors.New("dead pane")
	st := &fakeStore{
		ok:  true,
		run: domain.ReviewRun{ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
		prs: []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}},
	}
	reducer := &fakeReducer{err: sendErr}
	svc := New(nil, st, WithLifecycleReducer(reducer))

	if _, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictChangesRequested, "fix it", nil); !errors.Is(err, sendErr) {
		t.Fatalf("err = %v, want sendErr", err)
	}
	if st.run.Status != domain.ReviewRunComplete || st.run.DeliveredAt != nil || st.markCalls != 0 {
		t.Fatalf("failed delivery should leave completed/undelivered without stamp: %+v markCalls=%d", st.run, st.markCalls)
	}

	reducer.err = nil
	reducer.outcome = lifecycle.ReviewDeliverySent
	if _, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictChangesRequested, "fix it", nil); err != nil {
		t.Fatalf("retry Submit: %v", err)
	}
	if st.updateCalls != 1 || reducer.batchCalls != 2 || st.run.Status != domain.ReviewRunDelivered || st.run.DeliveredAt == nil {
		t.Fatalf("retry should not rewrite result and should stamp delivery: update=%d reducer=%d run=%+v", st.updateCalls, reducer.batchCalls, st.run)
	}
}

func TestSubmitCompletedRetryRejectsDifferentRecordedFields(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		findings []domain.ReviewFinding
	}{
		{name: "different body", body: "different"},
		{name: "different findings", body: "fix it", findings: []domain.ReviewFinding{{Path: "a.go", Line: 1, Body: "new finding"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := &fakeStore{ok: true, run: domain.ReviewRun{
				ID: "run-1", SessionID: "mer-1", PRURL: "pr1", TargetSHA: "sha1",
				Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested,
				Body: "fix it",
			}}
			reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
			svc := New(nil, st, WithLifecycleReducer(reducer))

			if _, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictChangesRequested, tt.body, tt.findings); !errors.Is(err, ErrInvalid) {
				t.Fatalf("err = %v, want ErrInvalid", err)
			}
			if st.updateCalls != 0 || st.markCalls != 0 || reducer.batchCalls != 0 {
				t.Fatalf("mismatched retry should not rewrite or deliver: update=%d mark=%d reducer=%d", st.updateCalls, st.markCalls, reducer.batchCalls)
			}
		})
	}
}

// recordingSink captures what the review service reports.
type recordingSink struct{ events []ports.TelemetryEvent }

func (r *recordingSink) Emit(_ context.Context, ev ports.TelemetryEvent) {
	r.events = append(r.events, ev)
}
func (r *recordingSink) Close(context.Context) error { return nil }

func (r *recordingSink) named(name string) []ports.TelemetryEvent {
	var out []ports.TelemetryEvent
	for _, ev := range r.events {
		if ev.Name == name {
			out = append(out, ev)
		}
	}
	return out
}

// Code review shipped with no telemetry at all, so there was no way to tell
// whether reviewers approve or request changes. This pins the outcome event.
func TestSubmitReportsReviewOutcome(t *testing.T) {
	created := time.Date(2026, 8, 4, 10, 0, 0, 0, time.UTC)
	store := &fakeStore{
		ok: true,
		run: domain.ReviewRun{
			ID: "run-1", SessionID: "worker-1", Status: domain.ReviewRunRunning,
			Harness: "claude-code", CreatedAt: created,
			PRURL: "https://github.com/acme/secret-repo/pull/7", TargetSHA: "deadbeefcafe",
		},
		prs: []domain.PullRequest{{URL: "https://github.com/acme/secret-repo/pull/7", Provider: "github", Host: "github.com", Repo: "acme/secret-repo", Number: 7, HeadSHA: "deadbeefcafe"}},
	}
	sink := &recordingSink{}
	svc := New(nil, store,
		WithTelemetry(sink),
		WithClock(func() time.Time { return created.Add(90 * time.Second) }),
		WithReviewPublisher(&fakePublisher{}),
	)

	ctx := context.WithValue(context.Background(), middleware.RequestIDKey, "req-1")
	if _, err := svc.Submit(ctx, "worker-1", "run-1",
		domain.VerdictChangesRequested, "please rename this", nil); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	got := sink.named("ao.review.submitted")
	if len(got) != 1 {
		t.Fatalf("ao.review.submitted count = %d, want 1", len(got))
	}
	p := got[0].Payload
	if p["verdict"] != string(domain.VerdictChangesRequested) {
		t.Fatalf("verdict = %#v, want changes_requested", p["verdict"])
	}
	if p["harness"] != "claude-code" {
		t.Fatalf("harness = %#v, want claude-code", p["harness"])
	}
	if p["duration_ms"] != int64(90_000) {
		t.Fatalf("duration_ms = %#v, want 90000", p["duration_ms"])
	}
	if p["posted_to_provider"] != true {
		t.Fatalf("posted_to_provider = %#v, want true", p["posted_to_provider"])
	}
	if got[0].SessionID == nil || *got[0].SessionID != "worker-1" {
		t.Fatalf("SessionID = %#v, want worker-1", got[0].SessionID)
	}
	// The emit path detaches from the request context on purpose; the request id
	// must still be carried so review rows join to the HTTP request.
	if got[0].RequestID != "req-1" {
		t.Fatalf("RequestID = %q, want req-1", got[0].RequestID)
	}
}

// The review body is reviewer prose about someone's source code, and the PR URL
// and SHA identify the repository. None may ever reach the payload, regardless of
// what the daemon's remote allowlist would strip later.
func TestSubmitNeverReportsReviewProseOrRepoIdentifiers(t *testing.T) {
	store := &fakeStore{
		ok: true,
		run: domain.ReviewRun{
			ID: "run-1", SessionID: "worker-1", Status: domain.ReviewRunRunning,
			Harness: "codex", CreatedAt: time.Now().UTC(),
			PRURL: "https://github.com/acme/secret-repo/pull/7", TargetSHA: "deadbeefcafe",
		},
	}
	sink := &recordingSink{}
	svc := New(nil, store, WithTelemetry(sink))

	body := "leaks credentials in src/config/prod.ts"
	if _, err := svc.Submit(context.Background(), "worker-1", "run-1",
		domain.VerdictChangesRequested, body, nil); err != nil {
		t.Fatalf("Submit: %v", err)
	}

	for _, ev := range sink.events {
		for key, value := range ev.Payload {
			text, ok := value.(string)
			if !ok {
				continue
			}
			for _, forbidden := range []string{body, "secret-repo", "deadbeefcafe", "prod.ts", "github.com"} {
				if strings.Contains(text, forbidden) {
					t.Fatalf("payload %q leaked %q: %q", key, forbidden, text)
				}
			}
		}
		if _, ok := ev.Payload["body"]; ok {
			t.Fatalf("payload carries a body key: %#v", ev.Payload)
		}
	}
	if p := sink.named("ao.review.submitted")[0].Payload; p["posted_to_provider"] != false {
		t.Fatalf("posted_to_provider = %#v, want false when nothing was posted", p["posted_to_provider"])
	}
}

// Re-submitting an already-complete run is idempotent in the store, so it must be
// idempotent in telemetry too, or a retrying reviewer would double-count verdicts.
func TestResubmitDoesNotDoubleReport(t *testing.T) {
	store := &fakeStore{
		ok: true,
		run: domain.ReviewRun{
			ID: "run-1", SessionID: "worker-1", Status: domain.ReviewRunRunning,
			Harness: "opencode", CreatedAt: time.Now().UTC(),
		},
	}
	sink := &recordingSink{}
	svc := New(nil, store, WithTelemetry(sink))

	for i := 0; i < 3; i++ {
		if _, err := svc.Submit(context.Background(), "worker-1", "run-1",
			domain.VerdictApproved, "ok", nil); err != nil {
			t.Fatalf("Submit %d: %v", i, err)
		}
	}
	if got := len(sink.named("ao.review.submitted")); got != 1 {
		t.Fatalf("ao.review.submitted count = %d, want 1 across three submits", got)
	}
}

// Every existing caller constructs the service without a sink, so an unwired
// service must stay silent rather than panic.
func TestServiceWithoutTelemetrySinkStaysSilent(t *testing.T) {
	store := &fakeStore{
		ok:  true,
		run: domain.ReviewRun{ID: "run-1", SessionID: "worker-1", Status: domain.ReviewRunRunning},
	}
	svc := New(nil, store)
	if _, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "ok", nil); err != nil {
		t.Fatalf("Submit without a sink: %v", err)
	}
}

// reviewErrorKind must distinguish the engine's sentinels. They are wrapped with
// %w and only become *apierr.Error at the HTTP boundary, so the generic
// classifier would report every trigger failure as "internal" and the
// trigger_failed event's error_kind could never say why.
func TestReviewErrorKindClassifiesEngineSentinels(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"invalid", fmt.Errorf("%w: no PR", reviewcore.ErrInvalid), "invalid"},
		{"not_found", fmt.Errorf("%w: worker gone", reviewcore.ErrNotFound), "not_found"},
		{"agent_unavailable", fmt.Errorf("%w", ports.ErrAgentBinaryNotFound), "agent_unavailable"},
		{"fallback_internal", errors.New("something unexpected"), "internal"},
	}
	for _, c := range cases {
		if got := reviewErrorKind(c.err); got != c.want {
			t.Errorf("%s: reviewErrorKind = %q, want %q", c.name, got, c.want)
		}
	}
}

// An automatic pass was previously invisible: only the manual Trigger emitted,
// so auto-review could not be told apart from manual review anywhere
// downstream even though the two answer different product questions.
func TestTriggerReportsWhoStartedThePass(t *testing.T) {
	cases := []struct {
		name string
		call func(*Service) error
		want string
	}{
		{"manual", func(s *Service) error {
			_, err := s.TriggerRequested(context.Background(), "worker-1", TriggerRequest{})
			return err
		}, "manual"},
		{"auto", func(s *Service) error {
			_, err := s.TriggerAuto(context.Background(), "worker-1", "claude-code")
			return err
		}, "auto"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sink := &recordingSink{}
			svc := New(nil, &fakeStore{}, WithTelemetry(sink))
			svc.engineTrigger = func(
				_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions,
			) (reviewcore.TriggerResult, error) {
				return reviewcore.TriggerResult{
					Run:         domain.ReviewRun{Harness: "claude-code"},
					CreatedRuns: []domain.ReviewRun{{ID: "run-1"}},
				}, nil
			}
			if err := c.call(svc); err != nil {
				t.Fatalf("trigger: %v", err)
			}
			got := sink.named("ao.review.triggered")
			if len(got) != 1 {
				t.Fatalf("ao.review.triggered count = %d, want 1", len(got))
			}
			if got[0].Payload["trigger"] != c.want {
				t.Fatalf("trigger = %#v, want %q", got[0].Payload["trigger"], c.want)
			}
			if _, ok := got[0].Payload["reused"]; ok {
				t.Fatalf("reused is still present: %#v", got[0].Payload["reused"])
			}
		})
	}
}

func TestTriggerFailureReportsWhichPassFailed(t *testing.T) {
	sink := &recordingSink{}
	svc := New(nil, &fakeStore{}, WithTelemetry(sink))
	svc.engineTrigger = func(
		_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions,
	) (reviewcore.TriggerResult, error) {
		return reviewcore.TriggerResult{}, fmt.Errorf("%w: no PR", reviewcore.ErrInvalid)
	}

	if _, err := svc.TriggerAuto(context.Background(), "worker-1", "codex"); err == nil {
		t.Fatal("TriggerAuto: want error")
	}
	if got := sink.named("ao.review.triggered"); len(got) != 0 {
		t.Fatalf("ao.review.triggered count = %d, want 0 on failure", len(got))
	}
	got := sink.named("ao.review.trigger_failed")
	if len(got) != 1 {
		t.Fatalf("ao.review.trigger_failed count = %d, want 1", len(got))
	}
	if got[0].Payload["error_kind"] != "invalid" || got[0].Payload["trigger"] != "auto" {
		t.Fatalf("payload = %#v, want error_kind=invalid trigger=auto", got[0].Payload)
	}
}

func TestTriggerRejectsInvalidReviewerConfigBeforeEngine(t *testing.T) {
	sink := &recordingSink{}
	svc := New(nil, &fakeStore{}, WithTelemetry(sink))
	called := false
	svc.engineTrigger = func(
		_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions,
	) (reviewcore.TriggerResult, error) {
		called = true
		return reviewcore.TriggerResult{}, nil
	}

	if _, err := svc.TriggerRequested(context.Background(), "worker-1", TriggerRequest{Config: domain.AgentConfig{Mode: "turbo"}}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	if called {
		t.Fatal("engineTrigger should not run for invalid config")
	}
	got := sink.named("ao.review.trigger_failed")
	if len(got) != 1 {
		t.Fatalf("ao.review.trigger_failed count = %d, want 1", len(got))
	}
	if got[0].Payload["error_kind"] != "invalid" || got[0].Payload["trigger"] != "manual" {
		t.Fatalf("payload = %#v, want error_kind=invalid trigger=manual", got[0].Payload)
	}
}

// The submitted event has to carry enough to tell a shallow automatic approval
// apart from a substantial manual changes-requested pass.
func TestSubmitReportsPassShapeNotItsContents(t *testing.T) {
	policyOff := false
	store := &fakeStore{
		ok: true,
		run: domain.ReviewRun{
			ID: "run-1", SessionID: "worker-1", Status: domain.ReviewRunRunning,
			Harness: "codex", TriggerSource: domain.ReviewTriggerAuto, CreatedAt: time.Now().UTC(),
		},
		sessionAutoInjectReview: &policyOff,
	}
	sink := &recordingSink{}
	svc := New(nil, store, WithTelemetry(sink))

	body := "rename this symbol"
	if _, err := svc.Submit(context.Background(), "worker-1", "run-1",
		domain.VerdictChangesRequested, body, nil); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	p := sink.named("ao.review.submitted")[0].Payload
	if p["trigger"] != string(domain.ReviewTriggerAuto) {
		t.Fatalf("trigger = %#v, want auto", p["trigger"])
	}
	if p["body_bytes"] != len(body) {
		t.Fatalf("body_bytes = %#v, want %d", p["body_bytes"], len(body))
	}
	if p["auto_inject"] != false {
		t.Fatalf("auto_inject = %#v, want false for a session with the policy off", p["auto_inject"])
	}
}
func TestRestartedManualPassIsNotReportedAsReused(t *testing.T) {
	sink := &recordingSink{}
	svc := New(nil, &fakeStore{}, WithTelemetry(sink))
	svc.engineTrigger = func(
		_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions,
	) (reviewcore.TriggerResult, error) {
		return reviewcore.TriggerResult{Run: domain.ReviewRun{Harness: "codex"}, Created: true, CreatedRuns: nil}, nil
	}

	if _, err := svc.TriggerRequested(context.Background(), "worker-1", TriggerRequest{Config: domain.AgentConfig{Model: "gpt-5-mini"}}); err != nil {
		t.Fatalf("TriggerRequested: %v", err)
	}
	got := sink.named("ao.review.triggered")
	if len(got) != 1 {
		t.Fatalf("ao.review.triggered count = %d, want 1", len(got))
	}
	if _, ok := got[0].Payload["reused"]; ok || got[0].Payload["created_runs"] != 0 {
		t.Fatalf("payload = %#v, want reused=false created_runs=0 for a restart", got[0].Payload)
	}
}

func TestReusedManualPassDoesNotReportNewReview(t *testing.T) {
	sink := &recordingSink{}
	svc := New(nil, &fakeStore{}, WithTelemetry(sink))
	svc.engineTrigger = func(
		_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions,
	) (reviewcore.TriggerResult, error) {
		return reviewcore.TriggerResult{Run: domain.ReviewRun{Harness: "codex"}, CreatedRuns: nil}, nil
	}

	if _, err := svc.TriggerRequested(context.Background(), "worker-1", TriggerRequest{Config: domain.AgentConfig{}}); err != nil {
		t.Fatalf("TriggerRequested: %v", err)
	}
	got := sink.named("ao.review.triggered")
	if len(got) != 0 {
		t.Fatalf("ao.review.triggered count = %d, want 0 for reuse", len(got))
	}
	if n := len(sink.events); n != 0 {
		t.Fatalf("emitted %d events, want none for a manual reuse", n)
	}
}

// An automatic sweep with an existing review or a skipped session is not a
// newly triggered review.
func TestReusedOrSkippedAutoPassDoesNotCountAsTriggered(t *testing.T) {
	cases := []struct {
		name    string
		result  reviewcore.TriggerResult
		harness any
	}{
		{"reused: a reviewer is already running", reviewcore.TriggerResult{
			Run: domain.ReviewRun{Harness: "claude-code"}, CreatedRuns: nil,
		}, "claude-code"},
		{"skipped: the session changed under the coordinator", reviewcore.TriggerResult{
			SkipReason: "worker_active",
		}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sink := &recordingSink{}
			svc := New(nil, &fakeStore{}, WithTelemetry(sink))
			svc.engineTrigger = func(
				_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions,
			) (reviewcore.TriggerResult, error) {
				return c.result, nil
			}

			for i := 0; i < 6; i++ {
				if _, err := svc.TriggerAuto(context.Background(), "worker-1", "claude-code"); err != nil {
					t.Fatalf("TriggerAuto %d: %v", i, err)
				}
			}
			got := sink.named("ao.review.triggered")
			if len(got) != 0 {
				t.Fatalf("ao.review.triggered count = %d, want 0", len(got))
			}
			if failed := sink.named("ao.review.trigger_failed"); len(failed) != 0 {
				t.Fatalf("ao.review.trigger_failed count = %d, want 0", len(failed))
			}
		})
	}
}

// --- Publication state machine (issue #5701) ---

func publicationTestService(t *testing.T, st *fakeStore, pub ports.SCMReviewPublisher) *Service {
	t.Helper()
	st.prs = []domain.PullRequest{{
		URL: "https://github.com/acme/app/pull/9", Provider: "github", Host: "github.com",
		Repo: "acme/app", Number: 9, HeadSHA: "sha1",
	}}
	return New(nil, st, WithReviewPublisher(pub), WithPRRefresher(stubRefresher{}))
}

func TestSubmitPublishesReviewOnceAndReturnsRecordedId(t *testing.T) {
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", BatchID: "batch-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunRunning,
	}}
	pub := &fakePublisher{result: ports.SCMReviewPublishResult{ReviewID: "9001", HTMLURL: "https://github.com/acme/app/pull/9#review-9001"}}
	svc := publicationTestService(t, st, pub)

	findings := []domain.ReviewFinding{{Path: "src/auth.go", Line: 42, Body: "Missing authorization check."}}
	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "needs auth", findings)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if pub.calls != 1 {
		t.Fatalf("publisher calls = %d, want 1", pub.calls)
	}
	if pub.last.CommitSHA != "sha1" || pub.last.Event != "REQUEST_CHANGES" || pub.last.Body != "needs auth\n\n<!-- ao-review-run:run-1 -->" || len(pub.last.Comments) != 1 || pub.last.Comments[0].Path != "src/auth.go" || pub.last.Comments[0].Line != 42 {
		t.Fatalf("publish request = %+v", pub.last)
	}
	if run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID != "9001" {
		t.Fatalf("run = publish %q id %q, want published/9001", run.PublishState, run.GithubReviewID)
	}
	// The recorded review state must match the verdict event the provider
	// accepted, not just the HTTP success (issue #188).
	if run.GithubReviewState != domain.GithubReviewChangesRequested {
		t.Fatalf("run github review state = %q, want CHANGES_REQUESTED", run.GithubReviewState)
	}

	// An identical resubmission must return the recorded result without
	// publishing again.
	run, err = svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "needs auth", findings)
	if err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	if pub.calls != 1 {
		t.Fatalf("publisher calls after resubmit = %d, want 1", pub.calls)
	}
	if run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID != "9001" {
		t.Fatalf("resubmitted run = %q/%q", run.PublishState, run.GithubReviewID)
	}
}

func TestSubmitZeroOneAndManyFindingsAllPublish(t *testing.T) {
	for _, tc := range []struct {
		name     string
		findings []domain.ReviewFinding
	}{
		{name: "zero findings"},
		{name: "one finding", findings: []domain.ReviewFinding{{Path: "a.go", Line: 1, Body: "boom"}}},
		{name: "many findings", findings: []domain.ReviewFinding{{Path: "a.go", Line: 1, Body: "boom"}, {Path: "b.go", Line: 2, Body: "also boom"}, {Path: "c.go", Line: 3, Body: "third"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeStore{ok: true, run: domain.ReviewRun{
				ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
				TargetSHA: "sha1", Status: domain.ReviewRunRunning,
			}}
			pub := &fakePublisher{result: ports.SCMReviewPublishResult{ReviewID: "42"}}
			svc := publicationTestService(t, st, pub)

			run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "review body", tc.findings)
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			if len(run.Findings) != len(tc.findings) || run.PublishState != domain.ReviewPublishPublished {
				t.Fatalf("run findings=%d publish=%q", len(run.Findings), run.PublishState)
			}
			if len(pub.last.Comments) != len(tc.findings) {
				t.Fatalf("comments = %d, want %d", len(pub.last.Comments), len(tc.findings))
			}
		})
	}
}

func TestSubmitProviderFailureRecordsFailedAndRetryRepublishes(t *testing.T) {
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunRunning,
	}}
	pub := &fakePublisher{err: errors.New("422: pull request head changed")}
	svc := publicationTestService(t, st, pub)

	if _, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "ship it", nil); err != nil {
		t.Fatalf("provider failure must not fail the submission: %v", err)
	}
	// The verdict event failed definitively, so the service made its explicit
	// COMMENT fallback attempt before recording the failure — both attempts
	// were rejected, and the verdict-event error is the recorded reason.
	if pub.calls != 2 || len(pub.events) != 2 || pub.events[0] != "APPROVE" || pub.events[1] != "COMMENT" {
		t.Fatalf("publisher calls/events = %d/%v, want 2/[APPROVE COMMENT]", pub.calls, pub.events)
	}
	if st.run.PublishState != domain.ReviewPublishFailed || st.run.PublishError == "" || strings.Contains(st.run.PublishError, "COMMENT") {
		t.Fatalf("run = %+v, want failed with the verdict-event error", st.run)
	}

	// The provider rejecting the request is definitive: the review was not
	// created, so a repeated submission may publish again.
	pub.err = nil
	pub.result = ports.SCMReviewPublishResult{ReviewID: "77"}
	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "ship it", nil)
	if err != nil {
		t.Fatalf("retry Submit: %v", err)
	}
	if pub.calls != 3 || run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID != "77" {
		t.Fatalf("retry: calls=%d publish=%q id=%q", pub.calls, run.PublishState, run.GithubReviewID)
	}
	// The accepted verdict event's state is written back to the run.
	if run.GithubReviewState != domain.GithubReviewApproved || st.run.GithubReviewState != domain.GithubReviewApproved {
		t.Fatalf("retry state run=%q store=%q, want APPROVED", run.GithubReviewState, st.run.GithubReviewState)
	}
}

func TestSubmitSelfReviewFallsBackToCommentAndRecordsOutcome(t *testing.T) {
	// GitHub rejects APPROVE and REQUEST_CHANGES from the PR author's own
	// account. The fallback to a COMMENT review is the explicit decision: the
	// run records published with the COMMENTED state and the rejection reason,
	// so the lost verdict state is visible in review_run (issue #188).
	for _, tc := range []struct {
		name    string
		verdict domain.ReviewVerdict
		event   string
		state   domain.GithubReviewState
	}{
		{name: "approved", verdict: domain.VerdictApproved, event: "APPROVE", state: domain.GithubReviewCommented},
		{name: "changes_requested", verdict: domain.VerdictChangesRequested, event: "REQUEST_CHANGES", state: domain.GithubReviewCommented},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeStore{ok: true, run: domain.ReviewRun{
				ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
				TargetSHA: "sha1", Status: domain.ReviewRunRunning,
			}}
			pub := &fakePublisher{failEvents: map[string]error{
				tc.event: errors.New("403: Can not approve your own pull request"),
			}}
			svc := publicationTestService(t, st, pub)

			run, err := svc.Submit(context.Background(), "worker-1", "run-1", tc.verdict, "review body", nil)
			if err != nil {
				t.Fatalf("Submit: %v", err)
			}
			if len(pub.events) != 2 || pub.events[0] != tc.event || pub.events[1] != "COMMENT" {
				t.Fatalf("events = %v, want [%s COMMENT]", pub.events, tc.event)
			}
			if run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID == "" {
				t.Fatalf("run = %q/%q, want published with a review id", run.PublishState, run.GithubReviewID)
			}
			if run.GithubReviewState != tc.state || st.run.GithubReviewState != tc.state {
				t.Fatalf("state run=%q store=%q, want %q", run.GithubReviewState, st.run.GithubReviewState, tc.state)
			}
			if !strings.Contains(run.PublishError, "published as COMMENT") || !strings.Contains(run.PublishError, tc.event) {
				t.Fatalf("publish error = %q, want the recorded fallback reason", run.PublishError)
			}
		})
	}
}

func TestSubmitRejectedInlineAnchorsFallBackToBodyOnlyComment(t *testing.T) {
	// Issue #221: when the verdict event and the inline-comment fallback are
	// both rejected — GitHub 422s on anchors outside the reviewed diff — the
	// last rung republishes body-only with the findings folded into the body
	// as text, so each finding survives with its path:line binding.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunRunning,
	}}
	pub := &fakePublisher{
		failEvents: map[string]error{
			"REQUEST_CHANGES": errors.New("github scm: 422 Unprocessable Entity (github errors: line 189 is not part of the diff)"),
		},
		failWhenComments: errors.New("github scm: 422 Unprocessable Entity (github errors: line 189 is not part of the diff)"),
	}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "review body", []domain.ReviewFinding{{Path: "a.go", Line: 189, Body: "boom"}})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(pub.events) != 3 || pub.events[0] != "REQUEST_CHANGES" || pub.events[1] != "COMMENT" || pub.events[2] != "COMMENT" {
		t.Fatalf("events = %v, want [REQUEST_CHANGES COMMENT COMMENT]", pub.events)
	}
	if run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID == "" {
		t.Fatalf("run = %q/%q, want published with a review id", run.PublishState, run.GithubReviewID)
	}
	if len(pub.last.Comments) != 0 {
		t.Fatalf("last attempt comments = %#v, want none", pub.last.Comments)
	}
	if !strings.Contains(pub.last.Body, "`a.go:189` — boom") || !strings.Contains(pub.last.Body, "ao-review-run:run-1") {
		t.Fatalf("body-only body missing finding text or marker: %q", pub.last.Body)
	}
	for _, want := range []string{"published as body-only COMMENT", "REQUEST_CHANGES", "inline comments"} {
		if !strings.Contains(run.PublishError, want) {
			t.Fatalf("publish error = %q, missing %q", run.PublishError, want)
		}
	}
}

func TestSubmitBodyOnlyFallbackUnknownOutcomeStaysUncertain(t *testing.T) {
	// The body-only rung obeys the same uncertainty contract as the COMMENT
	// fallback: an unknown outcome stays uncertain so recovery reconciles
	// against the provider instead of reposting.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunRunning,
	}}
	pub := &fakePublisher{
		failEvents: map[string]error{
			"APPROVE": errors.New("403: Can not approve your own pull request"),
		},
		failWhenComments:   errors.New("github scm: 422 Unprocessable Entity"),
		failWhenNoComments: fmt.Errorf("post timeout: %w", ports.ErrSCMPublishOutcomeUnknown),
	}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "review body", []domain.ReviewFinding{{Path: "a.go", Line: 7, Body: "boom"}})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(pub.events) != 3 {
		t.Fatalf("events = %v, want one verdict attempt, one inline fallback, one body-only", pub.events)
	}
	if run.PublishState != domain.ReviewPublishUncertain || run.PublishError == "" {
		t.Fatalf("run = %q/%q, want uncertain with a reason", run.PublishState, run.PublishError)
	}
	if !strings.Contains(run.PublishError, "body-only COMMENT outcome unknown") {
		t.Fatalf("publish error = %q, want the body-only unknown-outcome reason", run.PublishError)
	}
	if run.GithubReviewState != "" {
		t.Fatalf("state = %q, want empty for an unknown outcome", run.GithubReviewState)
	}
}

func TestSubmitAllPublicationRungsRejectedRecordsFailed(t *testing.T) {
	// When every rung is definitively rejected, the run fails with the
	// verdict-event rejection — the cause the review was published for — and
	// no review id, so a retry can republish without duplicating.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunRunning,
	}}
	pub := &fakePublisher{
		failEvents: map[string]error{
			"REQUEST_CHANGES": errors.New("github scm: 422 Unprocessable Entity (github errors: commit_id is not part of the pull request)"),
		},
		failWhenComments:   errors.New("github scm: 422 Unprocessable Entity (github errors: line is not part of the diff)"),
		failWhenNoComments: errors.New("github scm: 422 Unprocessable Entity (github errors: body is too long)"),
	}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "review body", []domain.ReviewFinding{{Path: "a.go", Line: 3, Body: "boom"}})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if pub.calls != 3 {
		t.Fatalf("publisher calls = %d, want 3", pub.calls)
	}
	if run.PublishState != domain.ReviewPublishFailed || run.GithubReviewID != "" {
		t.Fatalf("run = %q/%q, want failed with no review id", run.PublishState, run.GithubReviewID)
	}
	if !strings.Contains(run.PublishError, "commit_id is not part of the pull request") {
		t.Fatalf("publish error = %q, want the verdict-event rejection details", run.PublishError)
	}
}

func TestSubmitCommentFallbackUnknownOutcomeStaysUncertain(t *testing.T) {
	// When even the COMMENT fallback's outcome is unknown, the run must stay
	// uncertain — recovery reconciles it against the provider instead of
	// reposting a review that may already exist.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunRunning,
	}}
	pub := &fakePublisher{failEvents: map[string]error{
		"APPROVE": errors.New("403: Can not approve your own pull request"),
		"COMMENT": fmt.Errorf("post timeout: %w", ports.ErrSCMPublishOutcomeUnknown),
	}}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "review body", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(pub.events) != 2 {
		t.Fatalf("events = %v, want one verdict attempt and one fallback", pub.events)
	}
	if run.PublishState != domain.ReviewPublishUncertain || run.PublishError == "" {
		t.Fatalf("run = %q/%q, want uncertain with a reason", run.PublishState, run.PublishError)
	}
	if run.GithubReviewState != "" {
		t.Fatalf("state = %q, want empty for an unknown outcome", run.GithubReviewState)
	}
}

func TestSubmitInterruptedPublicationStaysUncertainUntilConfirmed(t *testing.T) {
	// Attempt interrupted mid-flight: the publishing state was persisted before
	// the provider call, then the daemon died. A resubmission must report the
	// uncertainty instead of blindly reposting.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested,
		Body: "fix it", PublishState: domain.ReviewPublishPublishing,
	}}
	pub := &fakePublisher{}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if pub.calls != 0 {
		t.Fatalf("publisher calls = %d, want 0 for an uncertain prior attempt", pub.calls)
	}
	if run.PublishState != domain.ReviewPublishUncertain || run.PublishError == "" {
		t.Fatalf("run = %q/%q, want uncertain with a reason", run.PublishState, run.PublishError)
	}
	if st.run.PublishState != domain.ReviewPublishUncertain {
		t.Fatalf("persisted state = %q, want uncertain", st.run.PublishState)
	}
}

func TestSubmitPublishingRunRecoversToPublishedWhenProviderHasReview(t *testing.T) {
	// The publication succeeded but the final store write was lost, leaving
	// the run in publishing. The provider lookup finds the run's marker in the
	// published review, so the run is upgraded to published — no repost, no
	// guess.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested,
		Body: "fix it", PublishState: domain.ReviewPublishPublishing,
	}}
	pub := &lookupPublisher{fakePublisher: &fakePublisher{}, found: true, result: ports.SCMReviewPublicationMatch{ReviewID: "9001", HTMLURL: "https://github.com/acme/app/pull/9#review-9001", State: "COMMENTED"}}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if pub.calls != 1 {
		t.Fatalf("lookup calls = %d, want 1", pub.calls)
	}
	if !strings.Contains(pub.lastLookup.BodyMarker, "ao-review-run:run-1") {
		t.Fatalf("lookup marker = %q, want the run's publication marker", pub.lastLookup.BodyMarker)
	}
	if pub.fakePublisher.calls != 0 {
		t.Fatalf("publisher calls = %d, want 0 for a recovered publication", pub.fakePublisher.calls)
	}
	if run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID != "9001" {
		t.Fatalf("run = %q/%q, want published/9001", run.PublishState, run.GithubReviewID)
	}
	// Recovery records the state the provider reports for the found review —
	// here a pre-fix COMMENTED publication — instead of deriving it from the
	// verdict (issue #188).
	if run.GithubReviewState != domain.GithubReviewCommented || st.run.GithubReviewState != domain.GithubReviewCommented {
		t.Fatalf("state run=%q store=%q, want COMMENTED", run.GithubReviewState, st.run.GithubReviewState)
	}
	if st.run.PublishState != domain.ReviewPublishPublished {
		t.Fatalf("persisted state = %q, want published", st.run.PublishState)
	}
}

func TestSubmitPublishingRunRepublishesWhenProviderHasNoReview(t *testing.T) {
	// A publishing state with a definitive "not found" from the provider
	// proves the interrupted attempt never created a review, so the submission
	// completes the publication instead of parking the run in uncertain.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested,
		Body: "fix it", PublishState: domain.ReviewPublishPublishing,
	}}
	pub := &lookupPublisher{fakePublisher: &fakePublisher{}}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if pub.fakePublisher.calls != 1 {
		t.Fatalf("publisher calls = %d, want 1 after a definitive not-found", pub.fakePublisher.calls)
	}
	if run.PublishState != domain.ReviewPublishPublished {
		t.Fatalf("run = %q, want published", run.PublishState)
	}
}

func TestSubmitUncertainRunRecoversToPublishedWhenProviderHasReview(t *testing.T) {
	// An uncertain run is upgraded to published the moment the provider
	// proves the review exists — recovery on evidence, never on a guess.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested,
		Body: "fix it", PublishState: domain.ReviewPublishUncertain,
	}}
	pub := &lookupPublisher{fakePublisher: &fakePublisher{}, found: true, result: ports.SCMReviewPublicationMatch{ReviewID: "9001"}}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if pub.fakePublisher.calls != 0 {
		t.Fatalf("publisher calls = %d, want 0 for a recovered publication", pub.fakePublisher.calls)
	}
	if run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID != "9001" {
		t.Fatalf("run = %q/%q, want published/9001", run.PublishState, run.GithubReviewID)
	}
}

func TestSubmitUncertainRunStaysUncertainWhenProviderHasNoReview(t *testing.T) {
	// Without proof the review exists, an uncertain run keeps its absorbing
	// contract: reported, never blindly reposted.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested,
		Body: "fix it", PublishState: domain.ReviewPublishUncertain,
	}}
	pub := &lookupPublisher{fakePublisher: &fakePublisher{}}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if pub.fakePublisher.calls != 0 {
		t.Fatalf("publisher calls = %d, want 0 for an unconfirmed uncertain run", pub.fakePublisher.calls)
	}
	if run.PublishState != domain.ReviewPublishUncertain {
		t.Fatalf("run = %q, want uncertain", run.PublishState)
	}
}

func TestSubmitPublishingRunStaysUncertainWhenLookupFails(t *testing.T) {
	// A failed provider lookup carries no information: the interrupted
	// publication keeps the conservative downgrade to uncertain.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested,
		Body: "fix it", PublishState: domain.ReviewPublishPublishing,
	}}
	pub := &lookupPublisher{fakePublisher: &fakePublisher{}, err: errors.New("lookup unavailable")}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if pub.fakePublisher.calls != 0 {
		t.Fatalf("publisher calls = %d, want 0 when the lookup fails", pub.fakePublisher.calls)
	}
	if run.PublishState != domain.ReviewPublishUncertain {
		t.Fatalf("run = %q, want uncertain", run.PublishState)
	}
}

func TestSubmitPublishStateReReadFailureRecordsUncertain(t *testing.T) {
	// A store error while re-reading the publication state leaves the outcome
	// unknown: never publish on a guess, and surface the reason to the CLI.
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested,
		Body: "fix it", PublishState: domain.ReviewPublishPending,
	}}
	st.getRunErr = errors.New("db unavailable")
	pub := &fakePublisher{}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "fix it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if pub.calls != 0 {
		t.Fatalf("publisher calls = %d, want 0 when the state re-read fails", pub.calls)
	}
	if run.PublishState != domain.ReviewPublishUncertain || !strings.Contains(run.PublishError, "publication state re-read failed") {
		t.Fatalf("run = %q/%q, want uncertain with a re-read reason", run.PublishState, run.PublishError)
	}
	if st.run.PublishState != domain.ReviewPublishUncertain {
		t.Fatalf("persisted state = %q, want uncertain", st.run.PublishState)
	}
}

// A transport outage or 5xx may have been processed by the provider: the run
// must land in uncertain (never failed), so a rerun cannot post a duplicate
// review. A definitive rejection stays failed and may republish.
func TestSubmitUnknownOutcomePublicationRecordsUncertain(t *testing.T) {
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunRunning,
	}}
	pub := &fakePublisher{err: fmt.Errorf("%w: POST repos/acme/app/pulls/9/reviews: TLS handshake timeout", ports.ErrSCMPublishOutcomeUnknown)}
	svc := publicationTestService(t, st, pub)

	run, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "ship it", nil)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if run.PublishState != domain.ReviewPublishUncertain || !strings.Contains(run.PublishError, "publication outcome unknown") {
		t.Fatalf("run = %q/%q, want uncertain with an unknown-outcome reason", run.PublishState, run.PublishError)
	}

	// The uncertain outcome blocks a blind repost.
	if _, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "ship it", nil); err != nil {
		t.Fatalf("resubmit: %v", err)
	}
	if pub.calls != 1 {
		t.Fatalf("publisher calls after resubmit = %d, want 1", pub.calls)
	}
}

// A vanished run row is the same never-publish-on-a-guess situation as a
// re-read error: record uncertainty instead of trusting the stale snapshot.
func TestPublishOneMissingRunRowRecordsUncertain(t *testing.T) {
	st := &fakeStore{ok: false, run: domain.ReviewRun{ID: "run-1"}}
	pub := &fakePublisher{}
	svc := publicationTestService(t, st, pub)

	run := domain.ReviewRun{ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9", TargetSHA: "sha1", PublishState: domain.ReviewPublishPending}
	svc.publishOne(context.Background(), "worker-1", &run, publishSubmit, "")

	if pub.calls != 0 {
		t.Fatalf("publisher calls = %d, want 0 when the run row is missing", pub.calls)
	}
	if run.PublishState != domain.ReviewPublishUncertain || !strings.Contains(run.PublishError, "row is missing") {
		t.Fatalf("in-memory run = %q/%q, want uncertain", run.PublishState, run.PublishError)
	}
	if st.run.PublishState != domain.ReviewPublishUncertain {
		t.Fatalf("persisted state = %q, want uncertain", st.run.PublishState)
	}
}

func TestSubmitManyConcurrentIdenticalSubmissionsPublishOnce(t *testing.T) {
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunRunning,
	}}
	pub := &fakePublisher{result: ports.SCMReviewPublishResult{ReviewID: "5"}}
	svc := publicationTestService(t, st, pub)

	const racers = 8
	start := make(chan struct{})
	results := make(chan error, racers)
	for i := 0; i < racers; i++ {
		go func() {
			<-start
			_, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "ship it", nil)
			results <- err
		}()
	}
	close(start)
	for i := 0; i < racers; i++ {
		if err := <-results; err != nil {
			t.Fatalf("concurrent submit: %v", err)
		}
	}
	if pub.calls != 1 {
		t.Fatalf("publisher calls = %d, want exactly 1", pub.calls)
	}
}

func TestSubmitFindingsSurviveInWorkerFeedbackBody(t *testing.T) {
	st := &fakeStore{ok: true, run: domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", BatchID: "batch-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunRunning,
	}}
	pub := &fakePublisher{result: ports.SCMReviewPublishResult{ReviewID: "8"}}
	svc := publicationTestService(t, st, pub)
	reducer := &fakeReducer{outcome: lifecycle.ReviewDeliverySent}
	svc.lifecycle = reducer

	findings := []domain.ReviewFinding{
		{Path: "src/auth.go", Line: 42, Body: "Missing authorization check."},
		{Path: "src/db.go", Line: 7, Body: "Unclosed transaction."},
	}
	if _, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictChangesRequested, "two problems", findings); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if len(reducer.gotBatch) != 1 {
		t.Fatalf("delivered batch = %+v", reducer.gotBatch)
	}
	body := reducer.gotBatch[0].Body
	if !strings.HasPrefix(body, "two problems") || !strings.Contains(body, "`src/auth.go:42` — Missing authorization check.") || !strings.Contains(body, "`src/db.go:7` — Unclosed transaction.") {
		t.Fatalf("worker feedback body lost findings: %q", body)
	}
	if reducer.gotBatch[0].GithubReviewID != "8" {
		t.Fatalf("delivered run githubReviewId = %q, want the published id", reducer.gotBatch[0].GithubReviewID)
	}
}
func TestTriggerRequestedEnablesAutoInjectOnlyAfterAPassStarts(t *testing.T) {
	off := false
	st := &fakeStore{sessionAutoInjectReview: &off}
	sink := &recordingSink{}
	svc := New(nil, st, WithTelemetry(sink))
	var gotOpts reviewcore.TriggerOptions
	svc.engineTrigger = func(_ context.Context, _ domain.SessionID, opts reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		gotOpts = opts
		return reviewcore.TriggerResult{Created: true, CreatedRuns: []domain.ReviewRun{{ID: "run-1"}}}, nil
	}

	out, err := svc.TriggerRequested(context.Background(), "worker-1", TriggerRequest{
		Harness: domain.ReviewerCodex, Source: domain.ReviewTriggerAgent, RejectReviewedHead: true, EnableAutoInject: true,
	})
	if err != nil {
		t.Fatalf("TriggerRequested: %v", err)
	}
	if !out.AutoInjectEnabled || len(st.autoInjectSets) != 1 || !st.autoInjectSets[0] {
		t.Fatalf("outcome=%+v sets=%v, want auto-inject turned on once", out, st.autoInjectSets)
	}
	if gotOpts.Source != domain.ReviewTriggerAgent || !gotOpts.RejectReviewedHead || gotOpts.Harness != domain.ReviewerCodex {
		t.Fatalf("engine opts = %+v, want the request forwarded", gotOpts)
	}
	if got := sink.named("ao.review.triggered"); len(got) != 1 || got[0].Payload["trigger"] != "agent" {
		t.Fatalf("triggered events = %+v, want one agent trigger", got)
	}

	// Already on: nothing to change and nothing to report.
	out, err = svc.TriggerRequested(context.Background(), "worker-1", TriggerRequest{Source: domain.ReviewTriggerAgent, EnableAutoInject: true})
	if err != nil {
		t.Fatalf("second TriggerRequested: %v", err)
	}
	if out.AutoInjectEnabled || len(st.autoInjectSets) != 1 {
		t.Fatalf("outcome=%+v sets=%v, want no second write", out, st.autoInjectSets)
	}
}

func TestTriggerRequestedLeavesAutoInjectWhenTheTriggerIsRejected(t *testing.T) {
	off := false
	st := &fakeStore{sessionAutoInjectReview: &off}
	svc := New(nil, st)
	svc.engineTrigger = func(_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		return reviewcore.TriggerResult{}, fmt.Errorf("%w: PR #1 head abc was already reviewed", reviewcore.ErrHeadAlreadyReviewed)
	}

	_, err := svc.TriggerRequested(context.Background(), "worker-1", TriggerRequest{Source: domain.ReviewTriggerAgent, RejectReviewedHead: true, EnableAutoInject: true})
	if !errors.Is(err, ErrHeadAlreadyReviewed) || !errors.Is(err, ErrConflict) {
		t.Fatalf("err = %v, want ErrHeadAlreadyReviewed", err)
	}
	if len(st.autoInjectSets) != 0 {
		t.Fatalf("a rejected trigger changed auto-inject: %v", st.autoInjectSets)
	}
	if kind := reviewErrorKind(err); kind != "conflict" {
		t.Fatalf("error kind = %q, want conflict", kind)
	}
}

func TestTriggerRequestedRejectsDaemonOnlySourceAndContradictoryPolicy(t *testing.T) {
	svc := New(nil, &fakeStore{})
	svc.engineTrigger = func(_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		t.Fatal("engine must not run")
		return reviewcore.TriggerResult{}, nil
	}
	for _, req := range []TriggerRequest{
		{Source: domain.ReviewTriggerAuto},
		{Source: "robot"},
		{Rerun: true, RejectReviewedHead: true},
	} {
		if _, err := svc.TriggerRequested(context.Background(), "worker-1", req); !errors.Is(err, ErrInvalid) {
			t.Fatalf("req %+v: err = %v, want ErrInvalid", req, err)
		}
	}
}

type fakePRRefresher struct {
	calls []string
	err   map[string]error
	// order records refreshes relative to the engine trigger.
	order *[]string
	// branchPRs, otherAuthorPRs, and findErr answer FindBranchPRs; finds
	// counts the lookups.
	branchPRs      []string
	otherAuthorPRs []string
	findErr        error
	finds          int
}

func (f *fakePRRefresher) FindBranchPRs(context.Context, domain.SessionID) (BranchPRs, error) {
	f.finds++
	return BranchPRs{Own: f.branchPRs, OtherAuthor: f.otherAuthorPRs}, f.findErr
}

func (f *fakePRRefresher) RefreshPR(_ context.Context, _ domain.SessionID, prURL string) error {
	f.calls = append(f.calls, prURL)
	if f.order != nil {
		*f.order = append(*f.order, "refresh "+prURL)
	}
	return f.err[prURL]
}

// A requested review fetches the worker's open PRs fresh first, so it reviews
// the commit really on the PR, and only then plans the pass.
func TestTriggerRequestedRefreshesOpenPRsBeforePlanning(t *testing.T) {
	var order []string
	st := &fakeStore{prs: []domain.PullRequest{
		{URL: "https://api/pr/1", HTMLURL: "https://github.com/o/r/pull/1"},
		{URL: "https://api/pr/2", HTMLURL: "https://github.com/o/r/pull/2", Merged: true},
	}}
	refresher := &fakePRRefresher{order: &order, err: map[string]error{"https://github.com/o/r/pull/1": errors.New("provider down")}}
	svc := New(nil, st, WithPRRefresher(refresher))
	svc.engineTrigger = func(_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		order = append(order, "trigger")
		return reviewcore.TriggerResult{Created: true}, nil
	}

	if _, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent, RejectReviewedHead: true}); err != nil {
		t.Fatalf("a failed best-effort refresh must fall back to stored facts: %v", err)
	}
	if strings.Join(order, ",") != "refresh https://github.com/o/r/pull/1,trigger" {
		t.Fatalf("order = %v, want the open PR refreshed (merged one skipped) before planning", order)
	}

	order = nil
	if _, err := svc.TriggerAuto(context.Background(), "mer-1", "claude-code"); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, ",") != "trigger" {
		t.Fatalf("auto-review must not refresh (the observer just ran): %v", order)
	}
}

// Naming a PR AO does not track yet attaches it and reviews only it. If it
// cannot be fetched there is nothing to review, so that is an error.
func TestTriggerRequestedNamedPRAttachesItAndTargetsIt(t *testing.T) {
	st := &fakeStore{}
	refresher := &fakePRRefresher{}
	svc := New(nil, st, WithPRRefresher(refresher))
	var got reviewcore.TriggerOptions
	svc.engineTrigger = func(_ context.Context, _ domain.SessionID, opts reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		got = opts
		return reviewcore.TriggerResult{Created: true}, nil
	}
	url := "https://github.com/o/r/pull/9"
	if _, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent, PRURL: " " + url + " "}); err != nil {
		t.Fatalf("TriggerRequested: %v", err)
	}
	if len(refresher.calls) != 1 || refresher.calls[0] != url || got.PRURL != url {
		t.Fatalf("refresh=%v target=%q, want the named PR attached then targeted", refresher.calls, got.PRURL)
	}

	refresher.err = map[string]error{url: fmt.Errorf("%w: owned", reviewcore.ErrPROwnedElsewhere)}
	if _, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{PRURL: url}); !errors.Is(err, ErrPROwnedElsewhere) {
		t.Fatalf("err = %v, want the attach failure for an untracked PR", err)
	}
}

// A review requested right after opening a PR, before the SCM observer has
// discovered it, attaches the one open PR from the worker's branch and
// reviews it instead of failing.
func TestTriggerRequestedAttachesTheBranchPRWhenNoneIsTracked(t *testing.T) {
	var order []string
	url := "https://github.com/o/r/pull/9"
	refresher := &fakePRRefresher{order: &order, branchPRs: []string{url}}
	svc := New(nil, &fakeStore{}, WithPRRefresher(refresher))
	svc.engineTrigger = func(_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		order = append(order, "trigger")
		return reviewcore.TriggerResult{Created: true}, nil
	}
	if _, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent}); err != nil {
		t.Fatalf("TriggerRequested: %v", err)
	}
	if strings.Join(order, ",") != "refresh "+url+",trigger" {
		t.Fatalf("order = %v, want the branch PR attached before planning", order)
	}

	// A failed lookup says so, with the exact retry, instead of claiming the
	// branch has no PR.
	order = nil
	refresher.branchPRs, refresher.findErr = nil, errors.New("provider down")
	_, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent})
	if !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "could not look up open PRs") || !strings.Contains(err.Error(), "`ao review trigger mer-1 --pr <url>`") {
		t.Fatalf("err = %v, want a lookup failure with the exact retry", err)
	}
	if len(order) != 0 {
		t.Fatalf("order = %v, want no attach and no planning", order)
	}
}

// A branch PR that cannot be attached right after the lookup found it (closed
// in between) is reported as found but not attached, keeping the claim's
// error class, and no review starts.
func TestTriggerRequestedReportsABranchPRThatCouldNotBeAttached(t *testing.T) {
	url := "https://github.com/o/r/pull/9"
	claimErr := fmt.Errorf("%w: pull request %s was not found on the provider", ErrNotFound, url)
	refresher := &fakePRRefresher{branchPRs: []string{url}, err: map[string]error{url: claimErr}}
	svc := New(nil, &fakeStore{}, WithPRRefresher(refresher))
	svc.engineTrigger = func(context.Context, domain.SessionID, reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		t.Fatal("a PR that could not be attached must not start a review")
		return reviewcore.TriggerResult{}, nil
	}
	_, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want the claim's ErrNotFound kept", err)
	}
	for _, want := range []string{"found PR " + url + " on worker \"mer-1\"'s branch but could not attach it", "`ao review trigger mer-1 --pr " + url + "`"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to contain %s", err, want)
		}
	}
}

// The engine may say the worker's branch has no open PR only when a lookup
// ran and found none, not when it was skipped.
func TestTriggerRequestedTellsTheEngineWhetherTheBranchLookupFoundNone(t *testing.T) {
	var got []bool
	trigger := func(_ context.Context, _ domain.SessionID, opts reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		got = append(got, opts.BranchPRLookupFoundNone)
		return reviewcore.TriggerResult{Created: true}, nil
	}
	open := &fakeStore{prs: []domain.PullRequest{{URL: "https://github.com/o/r/pull/8"}}}
	for _, svc := range []*Service{
		New(nil, &fakeStore{}, WithPRRefresher(&fakePRRefresher{})),
		New(nil, &fakeStore{}, WithPRRefresher(namedPRRefresher{})),
		New(nil, open, WithPRRefresher(&fakePRRefresher{})),
		New(nil, &fakeStore{}),
	} {
		svc.engineTrigger = trigger
		if _, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent}); err != nil {
			t.Fatalf("TriggerRequested: %v", err)
		}
	}
	if fmt.Sprint(got) != "[true false false false]" {
		t.Fatalf("lookup found none = %v, want true only after a lookup that found nothing", got)
	}
}

// namedPRRefresher refreshes named PRs but cannot look up a branch's PRs.
type namedPRRefresher struct{}

func (namedPRRefresher) RefreshPR(context.Context, domain.SessionID, string) error { return nil }

// A session whose tracked PR was closed or merged may have opened a new PR on
// the same branch. With no open tracked PR, the branch lookup still runs and
// attaches it.
func TestTriggerRequestedAttachesTheBranchPRWhenOnlyAClosedPRIsTracked(t *testing.T) {
	var order []string
	url := "https://github.com/o/r/pull/9"
	st := &fakeStore{prs: []domain.PullRequest{{URL: "https://api/pr/8", HTMLURL: "https://github.com/o/r/pull/8", Closed: true}}}
	refresher := &fakePRRefresher{order: &order, branchPRs: []string{url}}
	svc := New(nil, st, WithPRRefresher(refresher))
	svc.engineTrigger = func(_ context.Context, _ domain.SessionID, _ reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		order = append(order, "trigger")
		return reviewcore.TriggerResult{Created: true}, nil
	}
	if _, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent, RejectReviewedHead: true}); err != nil {
		t.Fatalf("TriggerRequested: %v", err)
	}
	if strings.Join(order, ",") != "refresh "+url+",trigger" {
		t.Fatalf("order = %v, want the open branch PR attached before planning", order)
	}
}

func TestTriggerRequestedNamesEachBranchPRWhenSeveralAreOpen(t *testing.T) {
	refresher := &fakePRRefresher{branchPRs: []string{"https://github.com/o/r/pull/9", "https://github.com/o/r/pull/10"}}
	svc := New(nil, &fakeStore{}, WithPRRefresher(refresher))
	svc.engineTrigger = func(context.Context, domain.SessionID, reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		t.Fatal("ambiguous branch PRs must not start a review")
		return reviewcore.TriggerResult{}, nil
	}
	_, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	for _, want := range []string{"`ao review trigger mer-1 --pr https://github.com/o/r/pull/9`", "`ao review trigger mer-1 --pr https://github.com/o/r/pull/10`"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to contain %s", err, want)
		}
	}
	if len(refresher.calls) != 0 {
		t.Fatalf("attached %v, want nothing attached", refresher.calls)
	}
}

// A PR another developer opened on a branch of the same name is not attached
// on its own, the rule the SCM observer follows; the error says a PR from
// another author was found and gives the --pr override.
func TestTriggerRequestedDoesNotAttachAnotherAuthorsBranchPR(t *testing.T) {
	url := "https://github.com/o/r/pull/9"
	refresher := &fakePRRefresher{otherAuthorPRs: []string{url}}
	svc := New(nil, &fakeStore{}, WithPRRefresher(refresher))
	svc.engineTrigger = func(context.Context, domain.SessionID, reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		t.Fatal("another author's PR must not start a review")
		return reviewcore.TriggerResult{}, nil
	}
	_, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent})
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("err = %v, want ErrInvalid", err)
	}
	for _, want := range []string{"found a PR from another author on its branch", "`ao review trigger mer-1 --pr " + url + "`"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %v, want it to contain %s", err, want)
		}
	}
	if len(refresher.calls) != 0 {
		t.Fatalf("attached %v, want nothing attached", refresher.calls)
	}
}

// The worker's own PR is still attached when another author also has one on
// a branch of the same name.
func TestTriggerRequestedAttachesTheOwnBranchPRBesideAnotherAuthors(t *testing.T) {
	var order []string
	own := "https://github.com/o/r/pull/9"
	refresher := &fakePRRefresher{order: &order, branchPRs: []string{own}, otherAuthorPRs: []string{"https://github.com/o/r/pull/10"}}
	svc := New(nil, &fakeStore{}, WithPRRefresher(refresher))
	svc.engineTrigger = func(context.Context, domain.SessionID, reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		order = append(order, "trigger")
		return reviewcore.TriggerResult{Created: true}, nil
	}
	if _, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent}); err != nil {
		t.Fatalf("TriggerRequested: %v", err)
	}
	if strings.Join(order, ",") != "refresh "+own+",trigger" {
		t.Fatalf("order = %v, want only the worker's own PR attached", order)
	}
}

// Naming a PR with --pr stays the override: it is attached as named, without
// a branch lookup or an authorship check.
func TestTriggerRequestedNamedPRSkipsTheBranchLookup(t *testing.T) {
	var order []string
	url := "https://github.com/o/r/pull/9"
	refresher := &fakePRRefresher{order: &order, otherAuthorPRs: []string{url}}
	svc := New(nil, &fakeStore{}, WithPRRefresher(refresher))
	svc.engineTrigger = func(_ context.Context, _ domain.SessionID, opts reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
		order = append(order, "trigger "+opts.PRURL)
		return reviewcore.TriggerResult{Created: true}, nil
	}
	if _, err := svc.TriggerRequested(context.Background(), "mer-1", TriggerRequest{Source: domain.ReviewTriggerAgent, PRURL: url}); err != nil {
		t.Fatalf("TriggerRequested: %v", err)
	}
	if strings.Join(order, ",") != "refresh "+url+",trigger "+url || refresher.finds != 0 {
		t.Fatalf("order = %v finds = %d, want the named PR attached and reviewed without a branch lookup", order, refresher.finds)
	}
}

func TestApplyReviewActivitySignalChecksPickupIdentity(t *testing.T) {
	st := &fakeStore{reviewOK: true, review: domain.Review{ID: "review-1", SessionID: "worker-1", ReviewerLaunchID: "launch-1"}, run: domain.ReviewRun{ID: "run-1", ReviewID: "review-1", SessionID: "worker-1"}}
	svc := New(nil, st)
	signal := ActivitySignal{Event: "review-started", State: domain.ActivityActive, LaunchID: "launch-1", WorkerID: "worker-1", RunID: "run-1"}
	apply := func() error { return svc.ApplyReviewActivitySignal(context.Background(), "review-1", signal) }
	if err := apply(); err != nil {
		t.Fatal(err)
	}
	signal.RunID = "other"
	if err := apply(); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unrelated run: %v", err)
	}
	signal.RunID = "run-1"
	signal.WorkerID = "worker-2"
	if err := apply(); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong worker: %v", err)
	}
	if st.activityUpdates != 0 {
		t.Fatal("pickup leaked into generic hook handling")
	}
}

func TestTriggerAutoObservedPreservesExactTargetAndRefusesInvalidHandoff(t *testing.T) {
	const url = "https://api.github.com/repos/example/repo/pulls/7"
	head := strings.Repeat("a", 40)
	for _, tc := range []struct {
		name, url, head string
		callEngine      bool
	}{
		{"exact target", url, head, true},
		{"missing URL", "", head, false},
		{"noncanonical URL", " " + url, head, false},
		{"uppercase SHA", url, strings.ToUpper(head), false},
		{"short SHA", url, "abc", false},
		{"zero SHA", url, strings.Repeat("0", 40), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc := New(nil, &fakeStore{})
			called := 0
			svc.engineTrigger = func(_ context.Context, worker domain.SessionID, opts reviewcore.TriggerOptions) (reviewcore.TriggerResult, error) {
				called++
				if !tc.callEngine {
					t.Fatal("invalid observed target reached engine")
				}
				if worker != "worker-1" || opts.Harness != "claude-code" || opts.Source != domain.ReviewTriggerAuto ||
					opts.PRURL != url || opts.ObservedHeadSHA != head || opts.PushTriggered || opts.Rerun {
					t.Fatalf("unexpected observed trigger options: worker=%s opts=%+v", worker, opts)
				}
				// The engine owns the race under its lock. A stale/moved target
				// returns this skip; the service must not retry an unscoped pass.
				return reviewcore.TriggerResult{SkipReason: "observed_head_unverified"}, nil
			}
			got, err := svc.TriggerAutoObserved(context.Background(), "worker-1", "claude-code", tc.url, tc.head)
			wantCalls := 0
			if tc.callEngine {
				wantCalls = 1
			}
			if err != nil || got.SkipReason != "observed_head_unverified" || got.Created || called != wantCalls {
				t.Fatalf("result=%+v err=%v engine calls=%d want %d", got, err, called, wantCalls)
			}
		})
	}
}
