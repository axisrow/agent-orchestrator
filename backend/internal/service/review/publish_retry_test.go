package review

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

// retryGatePublisher is a fake GitHub transport whose PublishReview holds the
// first call open until released, so a second RetryPublication can be started
// while the first still owns the run.
type retryGatePublisher struct {
	mu      sync.Mutex
	calls   int
	release chan struct{}
	started chan struct{}
}

func (p *retryGatePublisher) PublishReview(_ context.Context, _ ports.SCMReviewPublishRequest) (ports.SCMReviewPublishResult, error) {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	if p.started != nil {
		close(p.started)
	}
	<-p.release
	return ports.SCMReviewPublishResult{ReviewID: "gh-retry-1", State: "COMMENTED"}, nil
}

func (p *retryGatePublisher) FindPublishedReview(_ context.Context, _ ports.SCMPRRef, _ ports.SCMReviewPublicationLookup) (ports.SCMReviewPublicationMatch, bool, error) {
	return ports.SCMReviewPublicationMatch{}, false, nil
}

func retriableRun(publishState domain.ReviewRunPublishState) domain.ReviewRun {
	return domain.ReviewRun{
		ID: "run-1", SessionID: "worker-1", PRURL: "https://github.com/acme/app/pull/9",
		TargetSHA: "sha1", Status: domain.ReviewRunComplete,
		Verdict: domain.VerdictApproved, Body: "The saved review text.",
		PublishState: publishState,
	}
}

// Scenario 1: the publication POST was accepted but its response was lost (the
// run persisted uncertain). The explicit retry reconciles against the
// provider, records the existing review's id and actual state, and never posts
// a second time.
func TestRetryPublicationReconcilesLostResponseWithoutDuplicatePost(t *testing.T) {
	st := &fakeStore{ok: true, run: retriableRun(domain.ReviewPublishUncertain)}
	pub := &lookupPublisher{fakePublisher: &fakePublisher{}, found: true, result: ports.SCMReviewPublicationMatch{ReviewID: "9001", State: "COMMENTED"}}
	svc := publicationTestService(t, st, pub)
	svc.prRefresher = stubRefresher{err: errors.New("provider unreachable")}

	run, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if pub.fakePublisher.calls != 0 {
		t.Fatalf("publishes = %d, want no duplicate POST", pub.fakePublisher.calls)
	}
	if run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID != "9001" || run.GithubReviewState != contract.AOReviewGithubCommented {
		t.Fatalf("run = publish %q id %q state %q", run.PublishState, run.GithubReviewID, run.GithubReviewState)
	}
	if pub.lastLookup.BodyMarker == "" || pub.lastLookup.Body != "The saved review text." {
		t.Fatalf("lookup = %+v, want the run marker and saved body", pub.lastLookup)
	}
}

// Scenario 2: the POST was never accepted and the lookup definitively finds no
// review. The explicit retry publishes the saved result itself — the same run,
// no new review run is created.
func TestRetryPublicationPublishesUncertainRunAfterDefinitiveNotFound(t *testing.T) {
	st := &fakeStore{ok: true, run: retriableRun(domain.ReviewPublishUncertain)}
	pub := &lookupPublisher{fakePublisher: &fakePublisher{result: ports.SCMReviewPublishResult{ReviewID: "9002", State: "COMMENTED"}}}
	svc := publicationTestService(t, st, pub)

	run, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if pub.fakePublisher.calls != 1 {
		t.Fatalf("publishes = %d, want the explicit retry to have posted once", pub.fakePublisher.calls)
	}
	if run.ID != "run-1" || st.run.ID != "run-1" || len(st.batchRuns) != 0 {
		t.Fatalf("run = %q store runs = %#v, want the saved run only", run.ID, st.batchRuns)
	}
	if run.PublishState != domain.ReviewPublishPublished || run.GithubReviewID != "9002" {
		t.Fatalf("run = publish %q id %q", run.PublishState, run.GithubReviewID)
	}
}

// Scenario 3: the lookup is unavailable or inconclusive. The publication stays
// uncertain, nothing is posted, and the recorded error names the situation.
func TestRetryPublicationInconclusiveLookupStaysUncertainWithoutPosting(t *testing.T) {
	st := &fakeStore{ok: true, run: retriableRun(domain.ReviewPublishUncertain)}
	pub := &lookupPublisher{fakePublisher: &fakePublisher{}, err: errors.New("bad gateway")}
	svc := publicationTestService(t, st, pub)

	run, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
	if err != nil {
		t.Fatalf("recovery reports the run, not a transport error: %v", err)
	}
	if pub.fakePublisher.calls != 0 {
		t.Fatalf("publishes = %d, want none", pub.fakePublisher.calls)
	}
	if run.PublishState != domain.ReviewPublishUncertain || run.PublishError == "" {
		t.Fatalf("run = publish %q err %q, want uncertain with a reason", run.PublishState, run.PublishError)
	}
}

// Scenario 4: concurrent retries of the same run publish exactly once — the
// second attempt observes the first's publication and returns it.
func TestRetryPublicationConcurrentRetriesPublishOnce(t *testing.T) {
	st := &fakeStore{ok: true, run: retriableRun(domain.ReviewPublishPending)}
	pub := &retryGatePublisher{release: make(chan struct{}), started: make(chan struct{})}
	svc := publicationTestService(t, st, pub)

	firstErr := make(chan error, 1)
	go func() {
		_, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
		firstErr <- err
	}()
	<-pub.started

	secondErr := make(chan error, 1)
	go func() {
		_, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
		secondErr <- err
	}()
	close(pub.release)
	if err := <-firstErr; err != nil {
		t.Fatalf("first retry: %v", err)
	}
	if err := <-secondErr; err != nil {
		t.Fatalf("second retry: %v", err)
	}
	if pub.calls != 1 {
		t.Fatalf("publishes = %d, want exactly one", pub.calls)
	}
	if st.run.PublishState != domain.ReviewPublishPublished || st.run.GithubReviewID != "gh-retry-1" {
		t.Fatalf("run = publish %q id %q", st.run.PublishState, st.run.GithubReviewID)
	}
}

// Scenario 5: publication is blocked against a newer PR head, and a
// comment-only fallback is recorded as COMMENTED while the saved approved
// verdict stays untouched — a published comment is not a published approval.
func TestRetryPublicationBlocksStaleHeadAndKeepsCommentDistinctFromApproval(t *testing.T) {
	st := &fakeStore{ok: true, run: retriableRun(domain.ReviewPublishPending)}
	pub := &fakePublisher{}
	// publicationTestService seeds st.prs itself; this scenario needs the
	// stale head, so the tracked PR is set after the service is built.
	svc := publicationTestService(t, st, pub)
	st.prs = []domain.PullRequest{{
		URL: "https://github.com/acme/app/pull/9", Provider: "github", Host: "github.com",
		Repo: "acme/app", Number: 9, HeadSHA: "sha2",
	}}

	run, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
	if err != nil {
		t.Fatalf("recovery reports the block, not a transport error: %v", err)
	}
	if pub.calls != 0 {
		t.Fatalf("publishes = %d, want none", pub.calls)
	}
	if run.PublishState != domain.ReviewPublishFailed || !strings.Contains(run.PublishError, "sha1") {
		t.Fatalf("run = publish %q err %q, want a failed publication naming the reviewed commit", run.PublishState, run.PublishError)
	}

	// The same recovery on the current head, with GitHub refusing the verdict
	// event from the PR author's own account, falls back to a COMMENT review:
	// its recorded state stays COMMENTED and the verdict is never rewritten.
	st.prs[0].HeadSHA = "sha1"
	fallback := &fakePublisher{failEvents: map[string]error{"APPROVE": errors.New("403: Can not approve your own pull request")}, result: ports.SCMReviewPublishResult{ReviewID: "9003"}}
	svc = publicationTestService(t, st, fallback)
	run, err = svc.RetryPublication(context.Background(), "worker-1", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if run.PublishState != domain.ReviewPublishPublished || run.GithubReviewState != contract.AOReviewGithubCommented {
		t.Fatalf("run = publish %q github state %q, want a published comment", run.PublishState, run.GithubReviewState)
	}
	if run.Verdict != domain.VerdictApproved {
		t.Fatalf("verdict = %q, want the saved approved verdict untouched", run.Verdict)
	}
}

// A run whose review is already published is returned untouched: recovery
// never looks up or posts again.
func TestRetryPublicationAlreadyPublishedIsANoOp(t *testing.T) {
	run := retriableRun(domain.ReviewPublishPublished)
	run.GithubReviewID = "9000"
	run.GithubReviewState = contract.AOReviewGithubCommented
	st := &fakeStore{ok: true, run: run}
	pub := &lookupPublisher{fakePublisher: &fakePublisher{}}
	svc := publicationTestService(t, st, pub)

	got, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
	if err != nil {
		t.Fatal(err)
	}
	if pub.fakePublisher.calls != 0 || pub.calls != 0 {
		t.Fatalf("publishes=%d lookups=%d, want none", pub.fakePublisher.calls, pub.calls)
	}
	if got.GithubReviewID != "9000" {
		t.Fatalf("run = %#v, want the recorded publication untouched", got)
	}
}

// A run without a completed verdict has nothing to publish.
func TestRetryPublicationRequiresACompletedVerdict(t *testing.T) {
	run := retriableRun(domain.ReviewPublishPending)
	run.Status = domain.ReviewRunRunning
	st := &fakeStore{ok: true, run: run}
	svc := publicationTestService(t, st, &fakePublisher{})

	if _, err := svc.RetryPublication(context.Background(), "worker-1", "run-1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("error = %v, want ErrInvalid", err)
	}
}

// Without a publisher there is no recovery surface.
func TestRetryPublicationWithoutPublisherIsInvalid(t *testing.T) {
	st := &fakeStore{ok: true, run: retriableRun(domain.ReviewPublishPending)}
	svc := New(nil, st)

	if _, err := svc.RetryPublication(context.Background(), "worker-1", "run-1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("error = %v, want ErrInvalid", err)
	}
}

// An unknown run is not found, and a run from another session is refused.
func TestRetryPublicationRejectsForeignOrMissingRuns(t *testing.T) {
	st := &fakeStore{ok: true, run: retriableRun(domain.ReviewPublishPending)}
	svc := publicationTestService(t, st, &fakePublisher{})

	if _, err := svc.RetryPublication(context.Background(), "worker-1", "run-other"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing run error = %v, want ErrNotFound", err)
	}
	if _, err := svc.RetryPublication(context.Background(), "worker-2", "run-1"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("foreign run error = %v, want ErrInvalid", err)
	}
}

func TestRetryPublicationRequiresConfirmedMetadata(t *testing.T) {
	for _, state := range []domain.ReviewRunPublishState{
		domain.ReviewPublishUncertain, domain.ReviewPublishPublishing,
		domain.ReviewPublishFailed, domain.ReviewPublishPending,
	} {
		t.Run(string(state), func(t *testing.T) {
			st := &fakeStore{ok: true, run: retriableRun(state)}
			pub := &lookupPublisher{fakePublisher: &fakePublisher{}}
			svc := publicationTestService(t, st, pub)
			svc.prRefresher = stubRefresher{err: errors.New("provider unreachable")}
			run, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
			if err != nil {
				t.Fatal(err)
			}
			if pub.fakePublisher.calls != 0 || run.PublishAttempts != 0 {
				t.Fatalf("POSTs = %d, attempts = %d", pub.fakePublisher.calls, run.PublishAttempts)
			}
			if !strings.Contains(run.PublishError, "provider unreachable") || !strings.Contains(run.PublishError, "ao review publish") {
				t.Fatalf("missing cause or retry command: %q", run.PublishError)
			}
			if state == domain.ReviewPublishUncertain || state == domain.ReviewPublishPublishing {
				if run.PublishState != domain.ReviewPublishUncertain || pub.lastLookup.BodyMarker == "" {
					t.Fatalf("expected reconciliation and uncertain outcome, got %+v", run)
				}
			}

			svc.prRefresher = stubRefresher{}
			pub.fakePublisher.result = ports.SCMReviewPublishResult{ReviewID: "9004", State: "APPROVED"}
			recovered, err := svc.RetryPublication(context.Background(), "worker-1", run.ID)
			if err != nil || pub.fakePublisher.calls != 1 || recovered.GithubReviewID != "9004" {
				t.Fatalf("healthy retry: POSTs = %d, run = %+v, error = %v", pub.fakePublisher.calls, recovered, err)
			}
		})
	}
}

func TestRetryPublicationMissingMetadata(t *testing.T) {
	for _, missing := range []string{"refresher", "head"} {
		t.Run(missing, func(t *testing.T) {
			st := &fakeStore{ok: true, run: retriableRun(domain.ReviewPublishUncertain)}
			pub := &lookupPublisher{fakePublisher: &fakePublisher{}}
			svc := publicationTestService(t, st, pub)
			if missing == "refresher" {
				svc.prRefresher = nil
			} else {
				st.prs[0].HeadSHA = ""
			}
			run, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
			if err != nil || pub.fakePublisher.calls != 0 || run.PublishState != domain.ReviewPublishUncertain {
				t.Fatalf("POSTs = %d, state = %s, error = %v", pub.fakePublisher.calls, run.PublishState, err)
			}
		})
	}
}

func TestRetryPublicationMissingHeadAcrossRestart(t *testing.T) {
	for _, tc := range []struct {
		initial, want domain.ReviewRunPublishState
	}{
		{domain.ReviewPublishPending, domain.ReviewPublishFailed},
		{domain.ReviewPublishFailed, domain.ReviewPublishFailed},
		{domain.ReviewPublishPublishing, domain.ReviewPublishUncertain},
		{domain.ReviewPublishUncertain, domain.ReviewPublishUncertain},
	} {
		t.Run(string(tc.initial), func(t *testing.T) {
			st := &fakeStore{ok: true, run: retriableRun(tc.initial)}
			pub := &fakeGitHubProvider{}
			svc := publicationTestService(t, st, pub)
			st.prs[0].HeadSHA = ""
			run, err := svc.RetryPublication(context.Background(), "worker-1", "run-1")
			if err != nil {
				t.Fatal(err)
			}
			if run.PublishState != tc.want || pub.calls != 0 {
				t.Errorf("manual retry: state = %q, want %q, POSTs = %d", run.PublishState, tc.want, pub.calls)
			}

			// Restart with the persisted outcome and a still unknown head.
			seedRecoveryRun(st, st.run)
			restarted := New(nil, st, WithReviewPublisher(pub), WithPRRefresher(stubRefresher{}))
			if err := restarted.RecoverUncertainPublications(context.Background()); err != nil {
				t.Fatal(err)
			}
			if pub.calls != 0 || st.run.PublishAttempts != 0 || st.run.PublishState != tc.want {
				t.Fatalf("restart: POSTs = %d, attempts = %d, state = %q, want %q", pub.calls, st.run.PublishAttempts, st.run.PublishState, tc.want)
			}
		})
	}
}
