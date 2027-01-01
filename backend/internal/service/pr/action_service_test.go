package pr

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type fakeActionStore struct {
	pr          domain.PullRequest
	ok          bool
	checks      []domain.PullRequestCheck
	comments    []domain.PullRequestComment
	threads     []domain.PullRequestReviewThread
	reviews     []domain.PullRequestReview
	activeCount int
	published   []string
}

// Ordinary action fixtures model workers without a project QA policy.
func (f *fakeActionStore) GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error) {
	return domain.SessionRecord{}, true, nil
}

func (f *fakeActionStore) GetProject(context.Context, string) (domain.ProjectRecord, bool, error) {
	return domain.ProjectRecord{}, false, nil
}

func (f *fakeActionStore) ListQARunsBySession(context.Context, domain.SessionID) ([]domain.QARun, error) {
	return nil, nil
}

func (f *fakeActionStore) GetPR(context.Context, string) (domain.PullRequest, bool, error) {
	return f.pr, f.ok, nil
}

func (f *fakeActionStore) ListPublishedReviewGitHubIDsByPR(_ context.Context, _ string) ([]string, error) {
	return f.published, nil
}

func (f *fakeActionStore) GetPRByNumber(_ context.Context, number int) (domain.PullRequest, bool, error) {
	return f.pr, f.ok && f.pr.Number == number, nil
}

func (f *fakeActionStore) CountActivePRsByNumber(context.Context, int) (int, error) {
	if f.activeCount > 0 {
		return f.activeCount, nil
	}
	if f.ok {
		return 1, nil
	}
	return 0, nil
}

func (f *fakeActionStore) ListChecks(context.Context, string) ([]domain.PullRequestCheck, error) {
	return append([]domain.PullRequestCheck(nil), f.checks...), nil
}

func (f *fakeActionStore) ListPRComments(context.Context, string) ([]domain.PullRequestComment, error) {
	return append([]domain.PullRequestComment(nil), f.comments...), nil
}

func (f *fakeActionStore) ListPRReviewThreads(context.Context, string) ([]domain.PullRequestReviewThread, error) {
	return append([]domain.PullRequestReviewThread(nil), f.threads...), nil
}

func (f *fakeActionStore) ListPRReviews(context.Context, string) ([]domain.PullRequestReview, error) {
	return append([]domain.PullRequestReview(nil), f.reviews...), nil
}

type fakeActionWriter struct {
	writeCalls       int
	threadWriteCalls int
	resolvedThreads  []string
	threads          []domain.PullRequestReviewThread
	comments         []domain.PullRequestComment
	writeErr         error
	threadWriteErr   error
	mergedURL        string
	mergeCommitSHA   string
	mergedAt         time.Time
}

func (f *fakeActionWriter) MarkPRMerged(_ context.Context, prURL string, outcome ports.SCMPRObservation, mergedAt time.Time) error {
	f.writeCalls++
	if f.writeErr != nil {
		return f.writeErr
	}
	f.mergedURL = prURL
	f.mergeCommitSHA = outcome.MergeCommitSHA
	f.mergedAt = mergedAt
	return nil
}

func (f *fakeActionWriter) WriteSCMObservation(_ context.Context, _ domain.PullRequest, _ []domain.PullRequestCheck, _ []domain.PullRequestReview, threads []domain.PullRequestReviewThread, comments []domain.PullRequestComment, _ ports.ReviewWriteMode) error {
	f.writeCalls++
	if f.writeErr != nil {
		return f.writeErr
	}
	f.threads = append([]domain.PullRequestReviewThread(nil), threads...)
	f.comments = append([]domain.PullRequestComment(nil), comments...)
	return nil
}

func (f *fakeActionWriter) MarkPRReviewThreadResolved(_ context.Context, _ string, threadID string) error {
	f.threadWriteCalls++
	if f.threadWriteErr != nil {
		return f.threadWriteErr
	}
	f.resolvedThreads = append(f.resolvedThreads, threadID)
	return nil
}

type fakeSCMAction struct {
	observation     ports.SCMObservation
	review          ports.SCMReviewObservation
	reviewErr       error
	reviewCalls     int
	fetchErrs       []error                // scripted per-call failures for FetchPullRequests
	fetchObs        []ports.SCMObservation // per-call observation overrides for FetchPullRequests
	fetchCalls      int
	mergeErr        error
	request         ports.SCMMergeRequest
	mergeCalls      int
	resolveErr      error
	resolveErrs     []error
	resolveCalls    int
	resolveRequests []ports.SCMReviewResolveRequest
}

type fakeActionLifecycle struct {
	initiator ports.MergeInitiator
	calls     int
	sessionID domain.SessionID
	obs       ports.SCMObservation
	err       error
}

func (f *fakeActionLifecycle) ApplySCMObservation(ctx context.Context, sessionID domain.SessionID, obs ports.SCMObservation) error {
	f.calls++
	f.sessionID = sessionID
	f.initiator = ports.MergeInitiatorFromContext(ctx)
	f.obs = obs
	return f.err
}

func (f *fakeSCMAction) FetchPullRequests(context.Context, []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	f.fetchCalls++
	if len(f.fetchErrs) >= f.fetchCalls {
		return nil, f.fetchErrs[f.fetchCalls-1]
	}
	if len(f.fetchObs) >= f.fetchCalls {
		return []ports.SCMObservation{f.fetchObs[f.fetchCalls-1]}, nil
	}
	return []ports.SCMObservation{f.observation}, nil
}

func (f *fakeSCMAction) FetchReviewThreads(context.Context, ports.SCMPRRef) (ports.SCMReviewObservation, error) {
	f.reviewCalls++
	return f.review, f.reviewErr
}

func (f *fakeSCMAction) MergePullRequest(_ context.Context, request ports.SCMMergeRequest) (ports.SCMMergeResult, error) {
	f.mergeCalls++
	f.request = request
	return ports.SCMMergeResult{MergeCommitSHA: "merge-sha"}, f.mergeErr
}

func (f *fakeSCMAction) ResolveReviewThread(_ context.Context, request ports.SCMReviewResolveRequest) error {
	err := f.resolveErr
	if len(f.resolveErrs) >= f.resolveCalls+1 {
		err = f.resolveErrs[f.resolveCalls]
	}
	f.resolveCalls++
	f.resolveRequests = append(f.resolveRequests, request)
	return err
}

func mergeableActionFixture() (domain.PullRequest, *fakeSCMAction) {
	pr := domain.PullRequest{
		URL:          "https://github.com/acme/widgets/pull/42",
		Number:       42,
		Provider:     "github",
		Host:         "github.com",
		Repo:         "acme/widgets",
		HeadSHA:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Mergeability: domain.MergeMergeable,
	}
	scm := &fakeSCMAction{observation: ports.SCMObservation{
		Fetched:      true,
		PR:           ports.SCMPRObservation{URL: pr.URL, Number: pr.Number, HeadSHA: pr.HeadSHA},
		CI:           ports.SCMCIObservation{Summary: string(domain.CIPassing), HeadSHA: pr.HeadSHA},
		Mergeability: ports.SCMMergeabilityObservation{State: string(domain.MergeMergeable), Mergeable: true},
	}}
	return pr, scm
}

func TestActionServiceMerge_GuardsAndSquashMergesExactHead(t *testing.T) {
	pr, scm := mergeableActionFixture()
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	result, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if err != nil {
		t.Fatal(err)
	}
	if result.PRNumber != 42 || result.Method != "squash" || result.State != domain.PRStateMerged || result.MergeCommitSHA != "merge-sha" {
		t.Fatalf("result = %#v", result)
	}
	if scm.mergeCalls != 1 || scm.request.ExpectedHeadSHA != pr.HeadSHA || scm.request.Method != ports.SCMMergeSquash {
		t.Fatalf("request = %#v, calls = %d", scm.request, scm.mergeCalls)
	}
}

func TestActionServiceMerge_PersistsMergedStateImmediately(t *testing.T) {
	pr, scm := mergeableActionFixture()
	pr.SessionID = "session-1"
	mergedAt := time.Date(2026, 10, 19, 11, 6, 22, 0, time.UTC)
	writer := &fakeActionWriter{}
	lifecycle := &fakeActionLifecycle{}
	svc := NewActionService(ActionDeps{
		Store:       &fakeActionStore{pr: pr, ok: true},
		Reader:      scm,
		Merger:      scm,
		MergeWriter: writer,
		Lifecycle:   lifecycle,
		Clock:       func() time.Time { return mergedAt },
	})

	result, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if err != nil {
		t.Fatal(err)
	}
	if writer.writeCalls != 1 {
		t.Fatalf("writes=%d, want one merged-state write", writer.writeCalls)
	}
	if writer.mergedURL != pr.URL || writer.mergeCommitSHA != "merge-sha" || !writer.mergedAt.Equal(mergedAt) {
		t.Fatalf("persisted merge url=%q sha=%q at=%s", writer.mergedURL, writer.mergeCommitSHA, writer.mergedAt)
	}
	if !result.StateChangedAt.Equal(mergedAt) {
		t.Fatalf("result stateChangedAt = %s, want %s", result.StateChangedAt, mergedAt)
	}
	if lifecycle.calls != 1 || lifecycle.sessionID != pr.SessionID || !lifecycle.obs.PR.Merged || lifecycle.obs.PR.State != string(domain.PRStateMerged) || lifecycle.obs.PR.MergeCommitSHA != "merge-sha" || !lifecycle.obs.ObservedAt.Equal(mergedAt) {
		t.Fatalf("lifecycle calls=%d session=%q observation=%+v", lifecycle.calls, lifecycle.sessionID, lifecycle.obs)
	}
}

func TestActionServiceMerge_LocalWriteFailureStillReturnsRemoteSuccess(t *testing.T) {
	pr, scm := mergeableActionFixture()
	writer := &fakeActionWriter{writeErr: errors.New("database locked")}
	lifecycle := &fakeActionLifecycle{}
	var logs bytes.Buffer
	svc := NewActionService(ActionDeps{
		Store:       &fakeActionStore{pr: pr, ok: true},
		Reader:      scm,
		Merger:      scm,
		MergeWriter: writer,
		Lifecycle:   lifecycle,
		Logger:      slog.New(slog.NewTextHandler(&logs, nil)),
	})

	result, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if err != nil || result.State != domain.PRStateMerged {
		t.Fatalf("result=%+v err=%v, want authoritative merge success", result, err)
	}
	if !strings.Contains(logs.String(), "local state persistence failed") || !strings.Contains(logs.String(), pr.URL) {
		t.Fatalf("missing persistence diagnostic: %s", logs.String())
	}
	if lifecycle.calls != 0 {
		t.Fatalf("lifecycle calls=%d, want 0 without a durable merge state", lifecycle.calls)
	}
}

func TestActionServiceMerge_MergesAPRThatNeedsNoReview(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.review = ports.SCMReviewObservation{
		Decision: string(domain.ReviewNone),
		Reviews:  []ports.SCMReviewSummaryObservation{{ID: "r1", State: "COMMENTED"}},
	}
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	if _, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA}); err != nil {
		t.Fatal(err)
	}
	if scm.mergeCalls != 1 {
		t.Fatalf("merge calls = %d, want 1", scm.mergeCalls)
	}
}

func TestActionServiceMerge_RequiresTerminalSuccessfulCI(t *testing.T) {
	for _, tc := range []struct {
		summary string
		wantErr error
		calls   int
	}{
		{string(domain.CIPassing), nil, 1},
		{string(domain.CINone), nil, 1},
		{string(domain.CIFailing), ErrPRPreconditions, 0},
		{string(domain.CIPending), ErrPRPreconditions, 0},
		{string(domain.CIUnknown), ErrPRPreconditions, 0},
		{"", ErrPRPreconditions, 0},
		{"cancelled", ErrPRPreconditions, 0},
	} {
		t.Run("summary="+tc.summary, func(t *testing.T) {
			pr, scm := mergeableActionFixture()
			scm.observation.CI.Summary = tc.summary
			svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
			_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
			if !errors.Is(err, tc.wantErr) || scm.mergeCalls != tc.calls {
				t.Fatalf("err = %v, calls = %d, want %v and %d", err, scm.mergeCalls, tc.wantErr, tc.calls)
			}
		})
	}
}

func TestActionServiceMerge_FailsClosedForStaleHeadOrReadiness(t *testing.T) {
	pr, scm := mergeableActionFixture()
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"})
	if !errors.Is(err, ErrPRHeadChanged) || scm.mergeCalls != 0 {
		t.Fatalf("stale head error = %v, calls = %d", err, scm.mergeCalls)
	}

	pr, scm = mergeableActionFixture()
	scm.observation.CI.Summary = string(domain.CIPending)
	svc = NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	_, err = svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRPreconditions) || scm.mergeCalls != 0 {
		t.Fatalf("pending CI error = %v, calls = %d", err, scm.mergeCalls)
	}

	pr, scm = mergeableActionFixture()
	scm.observation.CI.HeadSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	svc = NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	_, err = svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRPreconditions) || scm.mergeCalls != 0 {
		t.Fatalf("CI of another head error = %v, calls = %d", err, scm.mergeCalls)
	}
}

// GitHub keeps an approval in force after later pushes unless the branch
// dismisses stale reviews, so an approved decision counts only with an
// approving review of the head being merged.
func TestActionServiceMerge_ApprovedDecisionNeedsAnApprovalOfTheHead(t *testing.T) {
	const (
		head      = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		earlier   = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		approved  = string(domain.ReviewApproved)
		commented = string(domain.ReviewNone)
	)
	for _, tc := range []struct {
		name    string
		reviews []ports.SCMReviewSummaryObservation
		merges  bool
	}{
		{name: "approved on the head", merges: true, reviews: []ports.SCMReviewSummaryObservation{{ID: "r1", State: approved, TargetSHA: strings.ToUpper(head)}}},
		{name: "re-approved after a push", merges: true, reviews: []ports.SCMReviewSummaryObservation{{ID: "r1", State: approved, TargetSHA: earlier}, {ID: "r2", State: approved, TargetSHA: head}}},
		{name: "approved on an earlier head", reviews: []ports.SCMReviewSummaryObservation{{ID: "r1", State: approved, TargetSHA: earlier}}},
		{name: "approval missing from the listed reviews"},
		{name: "only a comment on the head", reviews: []ports.SCMReviewSummaryObservation{{ID: "r1", State: commented, TargetSHA: head}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, scm := mergeableActionFixture()
			scm.observation.Provider = "github"
			scm.review = ports.SCMReviewObservation{Decision: approved, Reviews: tc.reviews}
			svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
			_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
			if tc.merges != (err == nil) || tc.merges != (scm.mergeCalls == 1) {
				t.Fatalf("err = %v, calls = %d, want merged = %v", err, scm.mergeCalls, tc.merges)
			}
		})
	}

	pr, scm := mergeableActionFixture()
	scm.observation.Provider = "gitlab"
	scm.review = ports.SCMReviewObservation{Decision: approved}
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	if _, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA}); err != nil || scm.mergeCalls != 1 {
		t.Fatalf("an approval without review commits still merges off GitLab: err = %v, calls = %d", err, scm.mergeCalls)
	}
}

// A failed provider refresh (network outage, rate limit, timeout) arrives as an
// unfetched placeholder carrying the cause. It must surface as "provider
// unavailable", never as "Unknown PR": the PR demonstrably exists — the user is
// looking at its card.
func TestActionServiceMerge_ProviderOutageIsNotUnknownPR(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.observation = ports.SCMObservation{
		Fetched: false,
		PR:      ports.SCMPRObservation{Number: pr.Number, URL: pr.URL},
		Error:   errors.New("github scm: POST graphql: net/http: TLS handshake timeout"),
	}
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRProviderUnavailable) {
		t.Fatalf("outage error = %v, want ErrPRProviderUnavailable", err)
	}
	if errors.Is(err, ErrPRNotFound) {
		t.Fatalf("outage must not map to ErrPRNotFound: %v", err)
	}
	if scm.mergeCalls != 0 {
		t.Fatalf("merge calls = %d, want 0", scm.mergeCalls)
	}

	// A top-level reader failure is likewise unavailable, not a 500 accident.
	svc = NewActionService(ActionDeps{
		Store:  &fakeActionStore{pr: pr, ok: true},
		Reader: failingReaderAction{err: errors.New("rate limit exceeded")},
		Merger: scm,
	})
	_, err = svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRProviderUnavailable) || errors.Is(err, ErrPRNotFound) {
		t.Fatalf("reader failure error = %v, want ErrPRProviderUnavailable", err)
	}
}

// A single transient provider failure on the merge refresh is absorbed by the
// bounded retry: the first click succeeds and the user never sees the outage.
func TestActionServiceMerge_SingleTransientRefreshFailureRetriesOnce(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.fetchErrs = []error{errors.New("github scm: POST graphql: net/http: TLS handshake timeout")}
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm, RetryBackoff: time.Millisecond})
	result, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if err != nil || result.State != domain.PRStateMerged || result.MergeCommitSHA != "merge-sha" {
		t.Fatalf("result=%+v err=%v, want first-click merge success", result, err)
	}
	if scm.fetchCalls != 2 || scm.mergeCalls != 1 {
		t.Fatalf("fetch calls=%d merge calls=%d, want 2 refresh attempts and one squash", scm.fetchCalls, scm.mergeCalls)
	}
}

// A persistent outage exhausts the bounded retries and surfaces the provider
// unavailable sentinel with the last provider cause attached.
func TestActionServiceMerge_PersistentOutageExhaustsRetries(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.fetchErrs = []error{
		errors.New("github scm: POST graphql: net/http: TLS handshake timeout"),
		errors.New("github scm: POST graphql: context deadline exceeded"),
		errors.New("unreached"),
	}
	var logs bytes.Buffer
	svc := NewActionService(ActionDeps{
		Store:        &fakeActionStore{pr: pr, ok: true},
		Reader:       scm,
		Merger:       scm,
		RetryBackoff: time.Millisecond,
		Logger:       slog.New(slog.NewTextHandler(&logs, nil)),
	})
	_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRProviderUnavailable) || !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Fatalf("err = %v, want provider unavailable with the last cause", err)
	}
	if scm.fetchCalls != mergeRefreshAttempts || scm.mergeCalls != 0 {
		t.Fatalf("fetch calls=%d merge calls=%d, want exactly %d refresh attempts and no squash", scm.fetchCalls, scm.mergeCalls, mergeRefreshAttempts)
	}
	if !strings.Contains(logs.String(), "pr merge refresh failed after retries") || !strings.Contains(logs.String(), "attempts=2") {
		t.Fatalf("missing retry diagnostics: %s", logs.String())
	}
}

// A second click after a failed one checks the provider again at once: nothing
// from the first click's outage, neither its answer nor a backoff window, sits
// in front of the next merge (issue #403).
func TestActionServiceMerge_SecondClickChecksTheProviderAnew(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.fetchErrs = []error{
		errors.New("github scm: POST graphql: net/http: TLS handshake timeout"),
		errors.New("github scm: POST graphql: context deadline exceeded"),
	}
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm, RetryBackoff: time.Millisecond})
	request := MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA}
	_, err := svc.Merge(context.Background(), request)
	if !errors.Is(err, ErrPRProviderUnavailable) || scm.mergeCalls != 0 {
		t.Fatalf("first click: err=%v merge calls=%d, want provider unavailable and no squash", err, scm.mergeCalls)
	}
	firstClickFetches := scm.fetchCalls

	// The provider is back: the next click reads it afresh and merges.
	result, err := svc.Merge(context.Background(), request)
	if err != nil || result.State != domain.PRStateMerged || result.MergeCommitSHA != "merge-sha" {
		t.Fatalf("second click: result=%+v err=%v, want a merge", result, err)
	}
	if scm.fetchCalls != firstClickFetches+1 || scm.mergeCalls != 1 {
		t.Fatalf("second click: fetch calls=%d merge calls=%d, want one fresh read and one squash", scm.fetchCalls, scm.mergeCalls)
	}
}

// A retry whose refresh finds the PR already merged reports success without a
// second squash: the earlier click won, and the lost response must not become
// an error or a duplicate merge.
func TestActionServiceMerge_RetryFindsAlreadyMergedSucceedsWithoutSecondSquash(t *testing.T) {
	pr, scm := mergeableActionFixture()
	pr.SessionID = "session-1"
	mergedAt := time.Date(2026, 11, 11, 9, 30, 0, 0, time.UTC)
	scm.fetchErrs = []error{errors.New("github scm: POST graphql: net/http: TLS handshake timeout")}
	// Positional scripting: call 1 is consumed by fetchErrs[0], so the merged
	// observation is the second call's scripted outcome.
	scm.fetchObs = []ports.SCMObservation{{}, {
		Fetched:    true,
		PR:         ports.SCMPRObservation{URL: pr.URL, Number: pr.Number, HeadSHA: pr.HeadSHA, Merged: true, MergeCommitSHA: "abc123merge"},
		ObservedAt: mergedAt,
	}}
	writer := &fakeActionWriter{}
	lifecycle := &fakeActionLifecycle{}
	svc := NewActionService(ActionDeps{
		Store:        &fakeActionStore{pr: pr, ok: true},
		Reader:       scm,
		Merger:       scm,
		MergeWriter:  writer,
		Lifecycle:    lifecycle,
		RetryBackoff: time.Millisecond,
	})
	result, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if err != nil {
		t.Fatal(err)
	}
	if result.State != domain.PRStateMerged || result.MergeCommitSHA != "abc123merge" || !result.StateChangedAt.Equal(mergedAt) {
		t.Fatalf("result = %#v, want already-merged success from the provider observation", result)
	}
	if scm.mergeCalls != 0 {
		t.Fatalf("merge calls = %d, want 0: no second squash after an already-merged outcome", scm.mergeCalls)
	}
	// The merged row and the session notice are persisted eagerly: a terminated
	// session is never reconciled by the observer, so waiting for its tick
	// would drop the merge.
	if writer.writeCalls != 1 || writer.mergeCommitSHA != "abc123merge" || writer.mergedURL != pr.URL {
		t.Fatalf("writer calls=%d sha=%q url=%q, want one eager merged-state write", writer.writeCalls, writer.mergeCommitSHA, writer.mergedURL)
	}
	if lifecycle.calls != 1 || lifecycle.sessionID != pr.SessionID || !lifecycle.obs.PR.Merged || lifecycle.obs.PR.MergeCommitSHA != "abc123merge" {
		t.Fatalf("lifecycle calls=%d session=%q observation=%+v, want one eager merge notice", lifecycle.calls, lifecycle.sessionID, lifecycle.obs)
	}
}

func TestActionServiceMerge_ReviewOutage(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		fetched, merged, changedHead       bool
		wantErr                            error
		wantFetch, wantReviews, wantWrites int
	}{
		{name: "unknown", merged: true, wantErr: ErrPRNotFound, wantFetch: 1},
		{name: "open", fetched: true, wantErr: ErrPRProviderUnavailable, wantFetch: 2, wantReviews: 2},
		{name: "already merged", fetched: true, merged: true, wantFetch: 1, wantWrites: 1},
		{name: "different head merged", fetched: true, merged: true, changedHead: true, wantErr: ErrPRHeadChanged, wantFetch: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr, scm := mergeableActionFixture()
			scm.reviewErr = errors.New("review endpoint unavailable")
			scm.observation.Fetched = tc.fetched
			scm.observation.PR.Merged = tc.merged
			if tc.changedHead {
				scm.observation.PR.HeadSHA = strings.Repeat("b", 40)
			}
			writer := &fakeActionWriter{}
			svc := NewActionService(ActionDeps{
				Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm,
				MergeWriter: writer, RetryBackoff: time.Millisecond,
			})
			result, err := svc.Merge(t.Context(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
			if !errors.Is(err, tc.wantErr) || (err == nil && result.State != domain.PRStateMerged) {
				t.Fatalf("state=%s err=%v, want error %v", result.State, err, tc.wantErr)
			}
			if scm.fetchCalls != tc.wantFetch || scm.reviewCalls != tc.wantReviews || scm.mergeCalls != 0 || writer.writeCalls != tc.wantWrites {
				t.Fatalf("fetch=%d reviews=%d merges=%d writes=%d", scm.fetchCalls, scm.reviewCalls, scm.mergeCalls, writer.writeCalls)
			}
		})
	}
}

// An ambiguous squash failure gets one recheck: when the provider shows the PR
// already merged, the action reports success instead of a duplicate-click error.
func TestActionServiceMerge_AmbiguousFailureRecheckFindsMerged(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.mergeErr = errors.New("github scm: POST merge: context deadline exceeded")
	scm.fetchObs = []ports.SCMObservation{scm.observation, {
		Fetched: true,
		PR:      ports.SCMPRObservation{URL: pr.URL, Number: pr.Number, HeadSHA: pr.HeadSHA, Merged: true, MergeCommitSHA: "deadbeef000"},
	}}
	writer := &fakeActionWriter{}
	lifecycle := &fakeActionLifecycle{}
	svc := NewActionService(ActionDeps{
		Store:        &fakeActionStore{pr: pr, ok: true},
		Reader:       scm,
		Merger:       scm,
		MergeWriter:  writer,
		Lifecycle:    lifecycle,
		RetryBackoff: time.Millisecond,
	})
	result, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if err != nil {
		t.Fatal(err)
	}
	if result.State != domain.PRStateMerged || result.MergeCommitSHA != "deadbeef000" {
		t.Fatalf("result = %#v, want merged success from the recheck", result)
	}
	if scm.mergeCalls != 1 || scm.fetchCalls != 2 {
		t.Fatalf("merge calls=%d fetch calls=%d, want one squash and one recheck", scm.mergeCalls, scm.fetchCalls)
	}
	if writer.writeCalls != 1 || writer.mergeCommitSHA != "deadbeef000" || lifecycle.calls != 1 || !lifecycle.obs.PR.Merged {
		t.Fatalf("writer calls=%d sha=%q lifecycle calls=%d, want eager persistence on the recheck path", writer.writeCalls, writer.mergeCommitSHA, lifecycle.calls)
	}
}

// An ambiguous failure the recheck cannot confirm still surfaces the original
// merge error: a failed lookup must not masquerade as success.
func TestActionServiceMerge_AmbiguousFailureWithoutMergeSurfacesError(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.mergeErr = errors.New("github scm: POST merge: connection reset by peer")
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm, RetryBackoff: time.Millisecond})
	_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if err == nil || !strings.Contains(err.Error(), "merge pull request") {
		t.Fatalf("err = %v, want the original merge error", err)
	}
	if scm.mergeCalls != 1 || scm.fetchCalls != 2 {
		t.Fatalf("merge calls=%d fetch calls=%d, want one squash and one recheck", scm.mergeCalls, scm.fetchCalls)
	}
}

// Regression: head and readiness sentinels reject without spending retries —
// only transient provider unavailability warrants a retry.
func TestActionServiceMerge_GuardFailuresDoNotRetry(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.observation.PR.HeadSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm, RetryBackoff: time.Millisecond})
	_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRHeadChanged) || scm.fetchCalls != 1 || scm.mergeCalls != 0 {
		t.Fatalf("refresh head error=%v fetch calls=%d merge calls=%d, want head-changed with no retry", err, scm.fetchCalls, scm.mergeCalls)
	}

	pr, scm = mergeableActionFixture()
	scm.observation.Mergeability = ports.SCMMergeabilityObservation{State: string(domain.MergeConflicting), Mergeable: false}
	svc = NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm, RetryBackoff: time.Millisecond})
	_, err = svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRPreconditions) || scm.fetchCalls != 1 || scm.mergeCalls != 0 {
		t.Fatalf("not-mergeable error=%v fetch calls=%d merge calls=%d, want preconditions with no retry", err, scm.fetchCalls, scm.mergeCalls)
	}
}

// Inline findings AO itself published are not human feedback: they must not
// block a merge as unresolved human comments.
func TestActionServiceMerge_PublishedReviewCommentsDoNotBlockMerge(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.review = ports.SCMReviewObservation{
		Decision: string(domain.ReviewNone),
		Threads: []ports.SCMReviewThreadObservation{{
			ID:       "thread-1",
			Comments: []ports.SCMReviewCommentObservation{{Author: "axisrow", ReviewID: "5328579754", Body: "non-blocking note"}},
		}},
	}
	store := &fakeActionStore{pr: pr, ok: true, published: []string{"5328579754"}}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Merger: scm})
	if _, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA}); err != nil {
		t.Fatalf("AO-published comment blocked merge: %v", err)
	}
	if scm.mergeCalls != 1 {
		t.Fatalf("merge calls = %d, want 1", scm.mergeCalls)
	}

	// A stale finding remains attributable by review id after approval,
	// even when both AO and the human use the same provider login.
	scm.review.Decision = string(domain.ReviewApproved)
	scm.review.Threads[0].Outdated = true
	if _, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA}); err != nil || scm.mergeCalls != 2 {
		t.Fatalf("approved stale AO finding: %v calls=%d", err, scm.mergeCalls)
	}

	// The same thread from a reviewer AO did not publish stays a blocker.
	store.published = []string{"0000000001"}
	svc = NewActionService(ActionDeps{Store: store, Reader: scm, Merger: scm})
	_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRPreconditions) || scm.mergeCalls != 2 {
		t.Fatalf("human thread error = %v, calls = %d", err, scm.mergeCalls)
	}
}

func TestHasUnresolvedHumanCommentsSkipsPublishedReviews(t *testing.T) {
	aoThread := ports.SCMReviewThreadObservation{ID: "t1", Comments: []ports.SCMReviewCommentObservation{{Author: "axisrow", ReviewID: "555"}}}
	humanThread := ports.SCMReviewThreadObservation{ID: "t2", Comments: []ports.SCMReviewCommentObservation{{Author: "alice", ReviewID: "777"}}}
	if hasUnresolvedHumanComments([]ports.SCMReviewThreadObservation{aoThread}, map[string]bool{"555": true}) {
		t.Fatal("AO-published thread counted as human feedback")
	}
	if !hasUnresolvedHumanComments([]ports.SCMReviewThreadObservation{humanThread}, map[string]bool{"555": true}) {
		t.Fatal("human thread not counted")
	}
	if !hasUnresolvedHumanComments([]ports.SCMReviewThreadObservation{aoThread}, nil) {
		t.Fatal("no set: conservative counting must stay")
	}
}

type failingReaderAction struct{ err error }

func (f failingReaderAction) FetchPullRequests(context.Context, []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	return nil, f.err
}

func (f failingReaderAction) FetchReviewThreads(context.Context, ports.SCMPRRef) (ports.SCMReviewObservation, error) {
	return ports.SCMReviewObservation{}, f.err
}

func TestScmRepoForPR_NestedNamespace(t *testing.T) {
	tests := []struct {
		name      string
		repo      string
		wantOK    bool
		wantOwner string
		wantName  string
	}{
		{
			name:      "nested GitLab namespace group/subgroup/project",
			repo:      "group/subgroup/project",
			wantOK:    true,
			wantOwner: "group/subgroup",
			wantName:  "project",
		},
		{
			name:      "standard owner/repo",
			repo:      "owner/repo",
			wantOK:    true,
			wantOwner: "owner",
			wantName:  "repo",
		},
		{
			name:   "single segment rejected",
			repo:   "single",
			wantOK: false,
		},
		{
			name:   "empty string rejected",
			repo:   "",
			wantOK: false,
		},
		{
			name:      "deeply nested group/a/b/c/project",
			repo:      "group/a/b/c/project",
			wantOK:    true,
			wantOwner: "group/a/b/c",
			wantName:  "project",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo, ok := scmRepoForPR(domain.PullRequest{Repo: tt.repo, Provider: "gitlab", Host: "gitlab.com"})
			if ok != tt.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if repo.Owner != tt.wantOwner {
				t.Errorf("Owner = %q, want %q", repo.Owner, tt.wantOwner)
			}
			if repo.Name != tt.wantName {
				t.Errorf("Name = %q, want %q", repo.Name, tt.wantName)
			}
		})
	}
}

func TestActionServiceMerge_MapsProviderConflict(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.mergeErr = ports.ErrSCMHeadChanged
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRHeadChanged) {
		t.Fatalf("error = %v", err)
	}
}

func TestActionServiceMerge_RequiresURLAndHeadSHA(t *testing.T) {
	pr, scm := mergeableActionFixture()
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	if _, err := svc.Merge(context.Background(), MergeRequest{PRID: "42"}); !errors.Is(err, ErrInvalidPR) {
		t.Fatalf("missing url error = %v, want ErrInvalidPR", err)
	}
	if _, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", PRURL: pr.URL}); !errors.Is(err, ErrInvalidPR) {
		t.Fatalf("missing head error = %v, want ErrInvalidPR", err)
	}
	if scm.mergeCalls != 0 {
		t.Fatalf("merge calls = %d, want 0", scm.mergeCalls)
	}
}

func TestActionServiceGetIdentity_ResolvesTrackedPR(t *testing.T) {
	pr, _ := mergeableActionFixture()
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}})
	identity, err := svc.GetIdentity(context.Background(), "42")
	if err != nil {
		t.Fatal(err)
	}
	if identity.Number != 42 || identity.URL != pr.URL || identity.HeadSHA != pr.HeadSHA {
		t.Fatalf("identity = %#v", identity)
	}
}

func TestActionServiceGetIdentity_RejectsUnknownNumber(t *testing.T) {
	pr, _ := mergeableActionFixture()
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr}})
	if _, err := svc.GetIdentity(context.Background(), "42"); !errors.Is(err, ErrPRNotFound) {
		t.Fatalf("error = %v, want ErrPRNotFound", err)
	}
}

func TestActionServiceGetIdentity_RejectsAmbiguousNumber(t *testing.T) {
	pr, _ := mergeableActionFixture()
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true, activeCount: 2}})
	if _, err := svc.GetIdentity(context.Background(), "42"); !errors.Is(err, ErrPRPreconditions) {
		t.Fatalf("error = %v, want ErrPRPreconditions", err)
	}
}

func TestActionServiceGetIdentity_RejectsUnknownHead(t *testing.T) {
	pr, _ := mergeableActionFixture()
	pr.HeadSHA = "short"
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}})
	if _, err := svc.GetIdentity(context.Background(), "42"); !errors.Is(err, ErrPRPreconditions) {
		t.Fatalf("error = %v, want ErrPRPreconditions", err)
	}
}

func TestActionServiceGetIdentity_RejectsInvalidID(t *testing.T) {
	pr, _ := mergeableActionFixture()
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}})
	for _, id := range []string{"", "0", "abc", "-1"} {
		if _, err := svc.GetIdentity(context.Background(), id); !errors.Is(err, ErrInvalidPR) {
			t.Fatalf("id %q error = %v, want ErrInvalidPR", id, err)
		}
	}
}

func TestActionServiceMerge_RejectsMalformedExplicitHeadSHA(t *testing.T) {
	pr, scm := mergeableActionFixture()
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	_, err := svc.Merge(context.Background(), MergeRequest{PRID: "42", ExpectedHeadSHA: "not-a-sha"})
	if !errors.Is(err, ErrInvalidPR) || scm.mergeCalls != 0 {
		t.Fatalf("error = %v, calls = %d", err, scm.mergeCalls)
	}
}

func TestActionServiceMerge_RejectsURLFromAnotherPR(t *testing.T) {
	pr, scm := mergeableActionFixture()
	svc := NewActionService(ActionDeps{Store: &fakeActionStore{pr: pr, ok: true}, Reader: scm, Merger: scm})
	_, err := svc.Merge(context.Background(), MergeRequest{PRID: "43", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
	if !errors.Is(err, ErrPRNotFound) || scm.mergeCalls != 0 {
		t.Fatalf("error = %v, calls = %d", err, scm.mergeCalls)
	}
}

func TestActionServiceResolveComments_ResolvesRemoteThreadsBeforeWritingLocalState(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.review = ports.SCMReviewObservation{Threads: []ports.SCMReviewThreadObservation{
		{ID: "thread-1"},
		{ID: "thread-2", Resolved: true},
		{ID: "thread-3"},
	}}
	store := &fakeActionStore{
		pr: pr, ok: true,
		threads:  []domain.PullRequestReviewThread{{ThreadID: "thread-1"}, {ThreadID: "thread-3"}},
		comments: []domain.PullRequestComment{{ID: "comment-1", ThreadID: "thread-1"}, {ID: "comment-3", ThreadID: "thread-3"}},
	}
	writer := &fakeActionWriter{}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Resolver: scm, Writer: writer})

	result, err := svc.ResolveComments(context.Background(), "42", nil)
	if err != nil {
		t.Fatal(err)
	}
	if result.Resolved != 2 || scm.resolveCalls != 2 || writer.threadWriteCalls != 2 {
		t.Fatalf("result=%+v resolveCalls=%d threadWriteCalls=%d", result, scm.resolveCalls, writer.threadWriteCalls)
	}
	for _, request := range scm.resolveRequests {
		if request.PR.Number != 42 || request.PR.Repo.Owner != "acme" || request.PR.Repo.Name != "widgets" {
			t.Fatalf("resolve request = %+v", request)
		}
	}
	if got := strings.Join(writer.resolvedThreads, ","); got != "thread-1,thread-3" {
		t.Fatalf("resolved thread ids = %q", got)
	}
}

func TestActionServiceResolveComments_ExplicitIDsAreDeduplicated(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.review = ports.SCMReviewObservation{Threads: []ports.SCMReviewThreadObservation{
		{ID: "thread-1", Comments: []ports.SCMReviewCommentObservation{{ID: "comment-1"}}},
		{ID: "thread-2", Comments: []ports.SCMReviewCommentObservation{{ID: "comment-2"}}},
	}}
	store := &fakeActionStore{pr: pr, ok: true}
	writer := &fakeActionWriter{}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Resolver: scm, Writer: writer})

	result, err := svc.ResolveComments(context.Background(), "42", []string{"thread-1", "", "thread-1", "thread-2"})
	if err != nil {
		t.Fatal(err)
	}
	if result.Resolved != 2 || scm.resolveCalls != 2 || writer.threadWriteCalls != 2 {
		t.Fatalf("result=%+v resolveCalls=%d", result, scm.resolveCalls)
	}
}

func TestActionServiceResolveComments_MapsCommentIDsAndRejectsUnknownIDs(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.review = ports.SCMReviewObservation{Threads: []ports.SCMReviewThreadObservation{
		{ID: "thread-1", Comments: []ports.SCMReviewCommentObservation{{ID: "comment-1"}}},
	}}
	store := &fakeActionStore{pr: pr, ok: true}
	writer := &fakeActionWriter{}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Resolver: scm, Writer: writer})

	result, err := svc.ResolveComments(context.Background(), "42", []string{"comment-1"})
	if err != nil || result.Resolved != 1 || len(scm.resolveRequests) != 1 || scm.resolveRequests[0].ThreadID != "thread-1" {
		t.Fatalf("comment id result=%+v err=%v requests=%+v", result, err, scm.resolveRequests)
	}

	scm.resolveRequests = nil
	_, err = svc.ResolveComments(context.Background(), "42", []string{"foreign-comment"})
	if !errors.Is(err, ErrPRPreconditions) || scm.resolveCalls != 1 {
		t.Fatalf("unknown id err=%v resolveCalls=%d, want precondition without provider mutation", err, scm.resolveCalls)
	}
}

func TestActionServiceResolveComments_RejectsPartialProviderListing(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.review = ports.SCMReviewObservation{Partial: true, Threads: []ports.SCMReviewThreadObservation{{ID: "thread-1"}}}
	store := &fakeActionStore{pr: pr, ok: true}
	writer := &fakeActionWriter{}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Resolver: scm, Writer: writer})

	if _, err := svc.ResolveComments(context.Background(), "42", nil); !errors.Is(err, ErrPRPreconditions) {
		t.Fatalf("error = %v, want incomplete observation precondition", err)
	}
	if scm.resolveCalls != 0 || writer.threadWriteCalls != 0 {
		t.Fatalf("remote resolves=%d local writes=%d, want 0", scm.resolveCalls, writer.threadWriteCalls)
	}
}

func TestActionServiceResolveComments_AllowsKnownExplicitIDFromPartialListing(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.review = ports.SCMReviewObservation{Partial: true, Threads: []ports.SCMReviewThreadObservation{{ID: "thread-1"}}}
	store := &fakeActionStore{pr: pr, ok: true}
	writer := &fakeActionWriter{}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Resolver: scm, Writer: writer})

	result, err := svc.ResolveComments(context.Background(), "42", []string{"thread-1"})
	if err != nil || result.Resolved != 1 || scm.resolveCalls != 1 || writer.threadWriteCalls != 1 {
		t.Fatalf("result=%+v err=%v resolves=%d writes=%d", result, err, scm.resolveCalls, writer.threadWriteCalls)
	}

	_, err = svc.ResolveComments(context.Background(), "42", []string{"unknown-thread"})
	if !errors.Is(err, ErrPRPreconditions) || scm.resolveCalls != 1 {
		t.Fatalf("unknown id err=%v resolves=%d, want precondition without mutation", err, scm.resolveCalls)
	}
}

func TestActionServiceResolveComments_RejectsAmbiguousActivePRNumber(t *testing.T) {
	pr, scm := mergeableActionFixture()
	store := &fakeActionStore{pr: pr, ok: true, activeCount: 2}
	writer := &fakeActionWriter{}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Resolver: scm, Writer: writer})

	if _, err := svc.ResolveComments(context.Background(), "42", nil); !errors.Is(err, ErrPRPreconditions) {
		t.Fatalf("error = %v, want ambiguous PR precondition", err)
	}
	if scm.resolveCalls != 0 || writer.threadWriteCalls != 0 {
		t.Fatalf("remote resolves=%d local writes=%d, want 0", scm.resolveCalls, writer.threadWriteCalls)
	}
}

func TestActionServiceResolveComments_PersistsSuccessfulSubsetBeforeProviderFailure(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.review = ports.SCMReviewObservation{Threads: []ports.SCMReviewThreadObservation{{ID: "thread-1"}, {ID: "thread-2"}}}
	scm.resolveErrs = []error{nil, errors.New("provider unavailable")}
	store := &fakeActionStore{pr: pr, ok: true}
	writer := &fakeActionWriter{}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Resolver: scm, Writer: writer})

	result, err := svc.ResolveComments(context.Background(), "42", nil)
	if err == nil || result.Resolved != 1 || writer.threadWriteCalls != 1 || len(writer.resolvedThreads) != 1 || writer.resolvedThreads[0] != "thread-1" {
		t.Fatalf("result=%+v err=%v writes=%d ids=%v", result, err, writer.threadWriteCalls, writer.resolvedThreads)
	}
}

func TestActionServiceResolveComments_RemoteFailureDoesNotWriteLocalState(t *testing.T) {
	pr, scm := mergeableActionFixture()
	scm.review = ports.SCMReviewObservation{Threads: []ports.SCMReviewThreadObservation{{ID: "thread-1"}}}
	scm.resolveErr = errors.New("provider unavailable")
	store := &fakeActionStore{pr: pr, ok: true}
	writer := &fakeActionWriter{}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Resolver: scm, Writer: writer})

	if _, err := svc.ResolveComments(context.Background(), "42", nil); err == nil {
		t.Fatal("expected provider error")
	}
	if writer.threadWriteCalls != 0 {
		t.Fatalf("threadWriteCalls=%d, want 0", writer.threadWriteCalls)
	}
}

func TestActionServiceResolveComments_NothingToResolve(t *testing.T) {
	pr, scm := mergeableActionFixture()
	store := &fakeActionStore{pr: pr, ok: true}
	writer := &fakeActionWriter{}
	svc := NewActionService(ActionDeps{Store: store, Reader: scm, Resolver: scm, Writer: writer})

	if _, err := svc.ResolveComments(context.Background(), "42", nil); !errors.Is(err, ErrNothingToResolve) {
		t.Fatalf("error=%v, want ErrNothingToResolve", err)
	}
	if writer.writeCalls != 0 || scm.resolveCalls != 0 {
		t.Fatalf("writes=%d resolves=%d, want 0", writer.writeCalls, scm.resolveCalls)
	}
}

type fakeReadyMarker struct {
	err  error
	ref  ports.SCMPRRef
	head string
}

func (f *fakeReadyMarker) MarkPullRequestReadyForReview(_ context.Context, ref ports.SCMPRRef, head string) error {
	f.ref, f.head = ref, head
	return f.err
}

func TestMarkReadyTrackedDraft(t *testing.T) {
	pr, _ := mergeableActionFixture()
	pr.SessionID = "s1"
	store := &fakeActionStore{pr: pr, ok: true}
	marker := &fakeReadyMarker{}
	var refreshed domain.SessionID
	svc := NewActionService(ActionDeps{Store: store, ReadyMarker: marker, RefreshSession: func(id domain.SessionID) { refreshed = id }})
	req := ReadyRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA}
	ctx := context.Background()
	if err := svc.MarkReady(ctx, req); !errors.Is(err, ErrPRRejected) {
		t.Fatalf("open: %v", err)
	}
	store.pr.Draft = true
	store.pr.HeadSHA = strings.Repeat("b", 40)
	if err := svc.MarkReady(ctx, req); !errors.Is(err, ErrPRHeadChanged) {
		t.Fatalf("stale: %v", err)
	}
	if marker.ref.URL != "" || refreshed != "" {
		t.Fatal("invalid action reached provider")
	}
	store.pr.HeadSHA = pr.HeadSHA
	if err := svc.MarkReady(ctx, req); err != nil {
		t.Fatal(err)
	}
	if marker.ref.URL != pr.URL || marker.ref.Number != 42 || marker.head != pr.HeadSHA || refreshed != pr.SessionID {
		t.Fatalf("marker=%+v refresh=%s", marker, refreshed)
	}

	refreshed = ""
	marker.err = errors.Join(errors.New("missing pull request"), ports.ErrSCMNotFound)
	if err := svc.MarkReady(ctx, req); !errors.Is(err, ErrPRNotFound) || refreshed != pr.SessionID {
		t.Fatalf("missing draft: err=%v refresh=%s", err, refreshed)
	}
}

// A lost response does not prove that the attempted squash won the race.
// The provider may instead report an external merge of a different head.
func TestActionServiceMerge_RecheckedPassport(t *testing.T) {
	for _, head := range []string{strings.Repeat("a", 40), strings.Repeat("b", 40)} {
		t.Run(head[:1], func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			store := sqlitetest.MustOpen(t)
			if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "demo", Path: t.TempDir(), RegisteredAt: now}); err != nil {
				t.Fatal(err)
			}
			session, err := store.CreateSession(ctx, domain.SessionRecord{ProjectID: "demo", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, CreatedAt: now, UpdatedAt: now})
			if err != nil {
				t.Fatal(err)
			}
			pr, scm := mergeableActionFixture()
			pr.SessionID = session.ID
			approval := domain.PullRequestReview{ID: "r", Author: "reviewer", State: domain.ReviewApproved, TargetSHA: pr.HeadSHA, SubmittedAt: now}
			if err := store.WriteSCMObservation(ctx, pr, nil, []domain.PullRequestReview{approval}, nil, nil, ports.ReviewWriteReplace); err != nil {
				t.Fatal(err)
			}
			commit := strings.Repeat("c", 40)
			scm.mergeErr = errors.New("lost response")
			scm.fetchObs = []ports.SCMObservation{scm.observation, {Fetched: true, PR: ports.SCMPRObservation{
				URL: pr.URL, Number: pr.Number, HeadSHA: head, Merged: true, MergedBy: "bot", MergeCommitSHA: commit, MergedAtProvider: now,
			}}}
			lifecycle := &fakeActionLifecycle{}
			svc := NewActionService(ActionDeps{Lifecycle: lifecycle, Store: store, MergeWriter: store, Reader: scm, Merger: scm, RetryBackoff: time.Millisecond})
			_, mergeErr := svc.Merge(ports.WithMergeInitiator(ctx, ports.MergeInitiatorAO), MergeRequest{PRID: "42", PRURL: pr.URL, ExpectedHeadSHA: pr.HeadSHA})
			if scm.mergeCalls != 1 || scm.fetchCalls != 2 || scm.request.ExpectedHeadSHA != pr.HeadSHA {
				t.Fatalf("calls: merge=%d fetch=%d err=%v", scm.mergeCalls, scm.fetchCalls, mergeErr)
			}
			report, err := svc.Passport(ctx, "42", pr.URL)
			if err != nil {
				t.Fatal(err)
			}
			same := head == pr.HeadSHA
			if lifecycle.calls != 1 || lifecycle.obs.PR.HeadSHA != head || (lifecycle.initiator == ports.MergeInitiatorAO) != same {
				t.Errorf("merge notice for %s: initiator=%q calls=%d", head, lifecycle.initiator, lifecycle.calls)
			}
			row, found, err := store.GetPR(ctx, pr.URL)
			if err != nil || !found || !row.MergedAtProvider.Equal(now) {
				t.Errorf("provider timestamp %v, found=%v err=%v", row.MergedAtProvider, found, err)
			}
			if !report.Merged || report.HeadSHA != head || report.MergeCommitSHA != commit || report.MergeActor != "bot" ||
				len(report.Reviews) != 1 || report.Reviews[0].MatchesHead != same || len(report.Associations) == 0 || report.Associations[len(report.Associations)-1].HeadSHA != head {
				t.Fatalf("inconsistent rechecked passport: %+v", report)
			}
			if same && mergeErr != nil || !same && !errors.Is(mergeErr, ErrPRHeadChanged) {
				t.Fatalf("unexpected merge result for %s: %v", head, mergeErr)
			}
		})
	}
}
