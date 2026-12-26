package review

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// fakeGitHubProvider is the offline stand-in for the publication path the
// automatic recovery of fork issue #407 reconciles against. Every PublishReview
// call answers with the transport shape that starts the whole story: the POST
// times out before its response headers arrive, so the caller cannot know
// whether the review was created. What actually happens at the provider is
// controlled by the fields: posts before unprocessed are lost before GitHub
// saw them; posts from respondFrom on answer normally. FindPublishedReview is
// the provider's list endpoints, scanning the bodies the same way the real
// adapter does.
type fakeGitHubProvider struct {
	mu            sync.Mutex
	calls         int
	unprocessed   int
	respondFrom   int
	reviewBodies  []string
	reviewStates  []string
	reviewIDs     []string
	commentBodies []string
	lookupErr     error
}

func (p *fakeGitHubProvider) PublishReview(_ context.Context, request ports.SCMReviewPublishRequest) (ports.SCMReviewPublishResult, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	index := p.calls
	p.calls++
	if index >= p.unprocessed {
		p.reviewBodies = append(p.reviewBodies, request.Body)
		p.reviewStates = append(p.reviewStates, "COMMENTED")
		p.reviewIDs = append(p.reviewIDs, fmt.Sprintf("gh-%d", index+1))
	}
	if index >= p.respondFrom {
		return ports.SCMReviewPublishResult{ReviewID: fmt.Sprintf("gh-%d", index+1), State: "COMMENTED"}, nil
	}
	return ports.SCMReviewPublishResult{}, fmt.Errorf("%w: POST reviews: http2: timeout awaiting response headers", ports.ErrSCMPublishOutcomeUnknown)
}

func (p *fakeGitHubProvider) FindPublishedReview(_ context.Context, _ ports.SCMPRRef, lookup ports.SCMReviewPublicationLookup) (ports.SCMReviewPublicationMatch, bool, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lookupErr != nil {
		return ports.SCMReviewPublicationMatch{}, false, p.lookupErr
	}
	for i, body := range p.reviewBodies {
		if strings.Contains(body, lookup.BodyMarker) {
			return ports.SCMReviewPublicationMatch{ReviewID: p.reviewIDs[i], State: p.reviewStates[i]}, true, nil
		}
	}
	for _, body := range p.commentBodies {
		if strings.Contains(body, lookup.BodyMarker) || (lookup.Body != "" && strings.Contains(body, lookup.Body)) {
			return ports.SCMReviewPublicationMatch{ReviewID: "comment-1", Comment: true}, true, nil
		}
	}
	return ports.SCMReviewPublicationMatch{}, false, nil
}

// withManualComment stores an operator-pasted verdict comment on the provider.
func withManualComment(p *fakeGitHubProvider, body string) *fakeGitHubProvider {
	p.commentBodies = append(p.commentBodies, body)
	return p
}

// seedRecoveryRun queues the run for the startup sweep, keeping the store's
// direct read (what recovery actually loads) and the sweep's candidate list
// consistent.
func seedRecoveryRun(st *fakeStore, run domain.ReviewRun) {
	st.run = run
	st.recoveryRuns = []domain.ReviewRun{run}
}

func uncertainRun() domain.ReviewRun {
	return domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunComplete,
		Verdict: domain.VerdictApproved, Body: "The saved review text.",
		PublishState: domain.ReviewPublishUncertain,
	}
}

// freshSubmitRun is a run that has not attempted publication yet — the shape a
// reviewer submission starts from, so the submit-time POST is the run's first.
func freshSubmitRun() domain.ReviewRun {
	run := uncertainRun()
	run.PublishState = domain.ReviewPublishPending
	return run
}

func autoTestService(t *testing.T, st *fakeStore, pub ports.SCMReviewPublisher) *Service {
	t.Helper()
	st.prs = []domain.PullRequest{{
		URL: "https://github.com/acme/app/pull/9", Provider: "github", Host: "github.com",
		Repo: "acme/app", Number: 9, HeadSHA: "sha1",
	}}
	return New(nil, st, WithReviewPublisher(pub), WithPublicationRetryDelay(time.Millisecond))
}

// autoTestServiceWithRefresher is autoTestService with a PR refresher wired,
// the shape the daemon always runs (backend/internal/daemon/lifecycle_wiring.go).
func autoTestServiceWithRefresher(t *testing.T, st *fakeStore, pub ports.SCMReviewPublisher, r PRRefresher) *Service {
	t.Helper()
	svc := autoTestService(t, st, pub)
	svc.prRefresher = r
	return svc
}

func waitForRun(t *testing.T, st *fakeStore, cond func(domain.ReviewRun) bool, msg string) domain.ReviewRun {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st.mu.Lock()
		run := st.run
		st.mu.Unlock()
		if cond(run) {
			return run
		}
		time.Sleep(2 * time.Millisecond)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	t.Fatalf("%s; last state = publish %q attempts %d err %q", msg, st.run.PublishState, st.run.PublishAttempts, st.run.PublishError)
	return domain.ReviewRun{}
}

// Scenario 1 of the issue: the first POST was accepted but its response was
// lost. The scheduled pass reconciles the marker and records the existing
// review without a second POST — total POSTs: 1.
func TestAutoRecoveryReconcilesAcceptedPostAfterLostResponse(t *testing.T) {
	st := &fakeStore{ok: true, run: func() domain.ReviewRun {
		run := freshSubmitRun()
		run.Status = domain.ReviewRunRunning
		return run
	}()}
	pub := &fakeGitHubProvider{}
	svc := autoTestService(t, st, pub)

	if _, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "The saved review text.", nil); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	run := waitForRun(t, st, func(r domain.ReviewRun) bool { return r.PublishState == domain.ReviewPublishPublished }, "recovery never published the accepted review")
	if pub.calls != 1 {
		t.Fatalf("POSTs = %d, want exactly 1", pub.calls)
	}
	if run.GithubReviewID != "gh-1" {
		t.Fatalf("github review id = %q, want the reconciled review", run.GithubReviewID)
	}
	if run.PublishAttempts != 1 {
		t.Fatalf("attempts = %d, want 1", run.PublishAttempts)
	}
}

// Scenario 2: the first POST was lost before GitHub saw it, the lookup
// definitively finds no marker, and exactly one automatic retry publishes the
// original verdict and body without another review run.
func TestAutoRecoveryRetriesOnceAfterDefinitiveNotFound(t *testing.T) {
	st := &fakeStore{ok: true, run: func() domain.ReviewRun {
		run := freshSubmitRun()
		run.Status = domain.ReviewRunRunning
		return run
	}()}
	pub := &fakeGitHubProvider{unprocessed: 1, respondFrom: 1}
	svc := autoTestService(t, st, pub)

	if _, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "The saved review text.", nil); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	run := waitForRun(t, st, func(r domain.ReviewRun) bool { return r.PublishState == domain.ReviewPublishPublished }, "the permitted retry never published")
	if pub.calls != 2 {
		t.Fatalf("POSTs = %d, want the lost POST plus one retry", pub.calls)
	}
	if run.ID != "run-1" || run.Verdict != domain.VerdictApproved || run.Body != "The saved review text." {
		t.Fatalf("run = %q/%q body %q, want the saved run, verdict, and body", run.ID, run.Verdict, run.Body)
	}
	if len(st.batchRuns) != 0 {
		t.Fatalf("runs = %#v, want no new review run", st.batchRuns)
	}
	if run.PublishAttempts != 2 {
		t.Fatalf("attempts = %d, want 2", run.PublishAttempts)
	}
}

// Repeated ambiguous results burn the persisted budget — the submit POST and
// one retry, both lost — and then stop: no unbounded retries across waits, and
// the run keeps an actionable reason naming the manual recovery.
func TestAutoRecoveryBudgetExhaustsAndStopsAfterRepeatedTimeouts(t *testing.T) {
	st := &fakeStore{ok: true, run: func() domain.ReviewRun {
		run := freshSubmitRun()
		run.Status = domain.ReviewRunRunning
		return run
	}()}
	pub := &fakeGitHubProvider{unprocessed: 99, respondFrom: 99}
	svc := autoTestService(t, st, pub)

	if _, err := svc.Submit(context.Background(), "worker-1", "run-1", domain.VerdictApproved, "The saved review text.", nil); err != nil {
		t.Fatalf("Submit: %v", err)
	}
	run := waitForRun(t, st, func(r domain.ReviewRun) bool { return strings.Contains(r.PublishError, "budget exhausted") }, "the budget never exhausted")
	if pub.calls != 2 {
		t.Fatalf("POSTs = %d, want the bounded budget of 2", pub.calls)
	}
	time.Sleep(50 * time.Millisecond)
	pub.mu.Lock()
	calls := pub.calls
	pub.mu.Unlock()
	if calls != 2 {
		t.Fatalf("POSTs after waiting = %d, want the budget to stop the loop", calls)
	}
	if !strings.Contains(run.PublishError, "ao review publish") {
		t.Fatalf("error = %q, want the manual recovery option", run.PublishError)
	}
}

// A failed lookup preserves the ambiguous outcome without posting and without
// chaining another pass; the next daemon start reconciles again.
func TestAutoRecoveryFailedLookupDoesNotPostOrReschedule(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, func() domain.ReviewRun {
		run := uncertainRun()
		run.PublishAttempts = 1
		return run
	}())
	pub := &fakeGitHubProvider{lookupErr: errors.New("bad gateway")}
	svc := autoTestService(t, st, pub)

	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatalf("RecoverUncertainPublications: %v", err)
	}
	if pub.calls != 0 {
		t.Fatalf("POSTs = %d, want none after a failed lookup", pub.calls)
	}
	st.mu.Lock()
	got := st.run
	st.mu.Unlock()
	if got.PublishState != domain.ReviewPublishUncertain || !strings.Contains(got.PublishError, "publication check failed") {
		t.Fatalf("run = publish %q err %q, want the uncertain reason", got.PublishState, got.PublishError)
	}
	if got.PublishAttempts != 1 {
		t.Fatalf("attempts = %d, want the failed lookup to leave the budget alone", got.PublishAttempts)
	}
	time.Sleep(20 * time.Millisecond)
	pub.mu.Lock()
	calls := pub.calls
	pub.mu.Unlock()
	if calls != 0 {
		t.Fatalf("POSTs after waiting = %d, want no chained pass", calls)
	}
}

// A manual comment already carries the verdict: neither the automatic pass nor
// an explicit retry posts again, the run is not published as an approval, and
// the recorded reason surfaces the comment.
func TestRecoveryManualCommentBlocksPostAndIsNotAnApproval(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, uncertainRun())
	pub := withManualComment(&fakeGitHubProvider{}, "The saved review text. (pasted by hand)")
	svc := autoTestService(t, st, pub)

	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatalf("RecoverUncertainPublications: %v", err)
	}
	if pub.calls != 0 {
		t.Fatalf("POSTs = %d, want none for a manual comment", pub.calls)
	}
	st.mu.Lock()
	got := st.run
	st.mu.Unlock()
	if got.PublishState != domain.ReviewPublishUncertain || !strings.Contains(got.PublishError, "manual pull request comment") {
		t.Fatalf("run = publish %q err %q, want uncertain naming the comment", got.PublishState, got.PublishError)
	}
	if got.GithubReviewState == domain.GithubReviewApproved {
		t.Fatalf("github state = %q, want the comment never counted as an approval", got.GithubReviewState)
	}

	// The explicit path is blocked by the same proof.
	if _, err := svc.RetryPublication(context.Background(), "worker-1", "run-1"); err != nil {
		t.Fatalf("RetryPublication: %v", err)
	}
	if pub.calls != 0 {
		t.Fatalf("POSTs after explicit retry = %d, want none", pub.calls)
	}
}

// A restart (a fresh service over the same store) reconciles the run the dead
// daemon left uncertain and publishes it within the budget — no duplicate, no
// new reviewer run.
func TestRestartRecoveryPublishesWithinBudget(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, func() domain.ReviewRun {
		run := uncertainRun()
		run.PublishAttempts = 1
		return run
	}())
	pub := &fakeGitHubProvider{}
	svc := autoTestService(t, st, pub)

	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatalf("RecoverUncertainPublications: %v", err)
	}
	got := waitForRun(t, st, func(r domain.ReviewRun) bool { return r.PublishState == domain.ReviewPublishPublished }, "restart recovery never published")
	if pub.calls != 1 {
		t.Fatalf("POSTs = %d, want the single budgeted retry", pub.calls)
	}
	if got.PublishAttempts != 2 {
		t.Fatalf("attempts = %d, want 2", got.PublishAttempts)
	}
}

// A run whose budget is spent stays uncertain with the reason across restarts,
// while the explicit manual recovery keeps working — that is what the budget
// must preserve.
func TestRestartBudgetExhaustedKeepsManualRecovery(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, func() domain.ReviewRun {
		run := uncertainRun()
		run.PublishAttempts = maxPublicationAttempts
		return run
	}())
	pub := &fakeGitHubProvider{respondFrom: 0}
	svc := autoTestServiceWithRefresher(t, st, pub, stubRefresher{})

	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatalf("RecoverUncertainPublications: %v", err)
	}
	if pub.calls != 0 {
		t.Fatalf("POSTs = %d, want none at budget exhaustion", pub.calls)
	}
	st.mu.Lock()
	got := st.run
	st.mu.Unlock()
	if got.PublishState != domain.ReviewPublishUncertain || !strings.Contains(got.PublishError, "budget exhausted") {
		t.Fatalf("run = publish %q err %q, want the exhaustion reason", got.PublishState, got.PublishError)
	}

	gotRun, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
	if err != nil {
		t.Fatalf("RetryPublication: %v", err)
	}
	if pub.calls != 1 {
		t.Fatalf("POSTs after manual retry = %d, want the manual option intact", pub.calls)
	}
	if gotRun.PublishState != domain.ReviewPublishPublished {
		t.Fatalf("run = publish %q, want the manual retry to have published", gotRun.PublishState)
	}
}

// Concurrent recovery passes, an explicit retry, and a sweep on one run
// publish exactly once: everything serializes on the publication guard, and
// the persisted budget absorbs the racing attempts.
func TestConcurrentRecoveryAndRetryPublishOnce(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, func() domain.ReviewRun {
		run := uncertainRun()
		run.PublishState = domain.ReviewPublishPublishing
		run.PublishAttempts = 1
		return run
	}())
	pub := &retryGatePublisher{release: make(chan struct{}), started: make(chan struct{})}
	svc := autoTestServiceWithRefresher(t, st, pub, stubRefresher{})

	errs := make(chan error, 3)
	for i := 0; i < 2; i++ {
		go func() { errs <- svc.RecoverUncertainPublications(context.Background()) }()
	}
	go func() { _, err := svc.RetryPublication(context.Background(), "worker-1", "run-1"); errs <- err }()
	<-pub.started
	close(pub.release)
	for i := 0; i < 3; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("recovery attempt: %v", err)
		}
	}
	if pub.calls != 1 {
		t.Fatalf("POSTs = %d, want exactly one", pub.calls)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.run.PublishState != domain.ReviewPublishPublished || st.run.GithubReviewID != "gh-retry-1" {
		t.Fatalf("run = publish %q id %q, want one recorded publication", st.run.PublishState, st.run.GithubReviewID)
	}
	if st.run.PublishAttempts != 2 {
		t.Fatalf("attempts = %d, want the single charged POST", st.run.PublishAttempts)
	}
}

// stubRefresher is the offline stand-in for the daemon's PR refresher: it
// reports whether the provider fetch for current pull request metadata
// succeeded.
type stubRefresher struct{ err error }

func (r stubRefresher) RefreshPR(context.Context, domain.SessionID, string) error { return r.err }

// Fork issue #407 remainder: an automatic pass whose provider refresh failed
// must not decide on stored facts the provider may have moved past — no POST,
// the run keeps its uncertainty with an actionable reason naming the manual
// recovery, and the budget stays uncharged.
func TestAutoRecoveryFailingRefreshBlocksPostAndLeavesReason(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, uncertainRun())
	pub := &fakeGitHubProvider{}
	svc := autoTestServiceWithRefresher(t, st, pub, stubRefresher{err: errors.New("provider unreachable")})

	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatalf("RecoverUncertainPublications: %v", err)
	}
	if pub.calls != 0 {
		t.Fatalf("POSTs = %d, want none without confirmed provider metadata", pub.calls)
	}
	st.mu.Lock()
	got := st.run
	st.mu.Unlock()
	if got.PublishState != domain.ReviewPublishUncertain || !strings.Contains(got.PublishError, "ao review publish") {
		t.Fatalf("run = publish %q err %q, want uncertain with the manual recovery option", got.PublishState, got.PublishError)
	}
	if !strings.Contains(got.PublishError, "metadata") {
		t.Fatalf("error = %q, want the unconfirmed-metadata cause", got.PublishError)
	}
	if got.PublishAttempts != 0 {
		t.Fatalf("attempts = %d, want the blocked pass to charge no budget", got.PublishAttempts)
	}
	time.Sleep(20 * time.Millisecond)
	pub.mu.Lock()
	calls := pub.calls
	pub.mu.Unlock()
	if calls != 0 {
		t.Fatalf("POSTs after waiting = %d, want no chained pass", calls)
	}
}

// Healthy control for the metadata gate: when the refresh confirms the
// provider's current facts, the existing bounded recovery still publishes —
// one budgeted POST on a definitive not-found.
func TestAutoRecoveryConfirmedMetadataStillPublishes(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, uncertainRun())
	pub := &fakeGitHubProvider{}
	svc := autoTestServiceWithRefresher(t, st, pub, stubRefresher{})

	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatalf("RecoverUncertainPublications: %v", err)
	}
	got := waitForRun(t, st, func(r domain.ReviewRun) bool { return r.PublishState == domain.ReviewPublishPublished }, "confirmed-metadata recovery never published")
	if pub.calls != 1 {
		t.Fatalf("POSTs = %d, want the single budgeted retry", pub.calls)
	}
	if got.PublishAttempts != 1 {
		t.Fatalf("attempts = %d, want 1", got.PublishAttempts)
	}
}

// The metadata gate blocks posting only: a publication the provider already
// holds still reconciles — a provider read is proof — when the refresh failed.
func TestAutoRecoveryFailingRefreshStillReconcilesExistingPublication(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, uncertainRun())
	pub := &fakeGitHubProvider{}
	pub.reviewBodies = append(pub.reviewBodies, "The saved review text.\n\n<!-- ao-review-run:run-1 -->")
	pub.reviewIDs = append(pub.reviewIDs, "gh-1")
	pub.reviewStates = append(pub.reviewStates, "COMMENTED")
	svc := autoTestServiceWithRefresher(t, st, pub, stubRefresher{err: errors.New("provider unreachable")})

	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatalf("RecoverUncertainPublications: %v", err)
	}
	if pub.calls != 0 {
		t.Fatalf("POSTs = %d, want reconciliation to post nothing", pub.calls)
	}
	st.mu.Lock()
	got := st.run
	st.mu.Unlock()
	if got.PublishState != domain.ReviewPublishPublished || got.GithubReviewID != "gh-1" {
		t.Fatalf("run = publish %q id %q, want the held review reconciled", got.PublishState, got.GithubReviewID)
	}
}

// A moved head or a closed PR blocks the automatic pass exactly as it blocks
// an explicit retry: no POST, a failed publication naming the reason.
func TestAutoRecoveryBlocksOnMovedHeadAndClosedPR(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, uncertainRun())
	pub := &fakeGitHubProvider{}
	svc := autoTestService(t, st, pub)

	st.prs[0].HeadSHA = "sha2"
	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatal(err)
	}
	if pub.calls != 0 {
		t.Fatalf("POSTs = %d, want none against a moved head", pub.calls)
	}
	st.mu.Lock()
	got := st.run
	st.mu.Unlock()
	if got.PublishState != domain.ReviewPublishFailed || !strings.Contains(got.PublishError, "sha1") {
		t.Fatalf("run = publish %q err %q, want failed naming the reviewed commit", got.PublishState, got.PublishError)
	}

	st.prs[0].HeadSHA = "sha1"
	st.prs[0].Closed = true
	seedRecoveryRun(st, func() domain.ReviewRun {
		run := uncertainRun()
		run.PublishError = ""
		return run
	}())
	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatal(err)
	}
	if pub.calls != 0 {
		t.Fatalf("POSTs = %d, want none against a closed PR", pub.calls)
	}
	// The lookup refuses a closed PR, so the outcome stays ambiguous (a
	// reopened PR may yet publish) with the reason recorded — the same shape an
	// explicit retry produces.
	st.mu.Lock()
	got = st.run
	st.mu.Unlock()
	if got.PublishState != domain.ReviewPublishUncertain || !strings.Contains(got.PublishError, "not open") {
		t.Fatalf("run = publish %q err %q, want uncertain naming the closed PR", got.PublishState, got.PublishError)
	}
}
