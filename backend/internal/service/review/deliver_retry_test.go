package review

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
)

// retryReducer scripts per-call delivery outcomes for the retry tests: the
// first pass meets a busy worker (Noop), later passes meet a workable one.
type retryReducer struct {
	mu       sync.Mutex
	outcomes []lifecycle.ReviewDeliveryOutcome
	calls    int
}

func (r *retryReducer) ApplyReviewBatch(_ context.Context, _ domain.SessionID, batchID string, results []lifecycle.ReviewResult) (lifecycle.ReviewDeliveryOutcome, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.calls
	r.calls++
	if i < len(r.outcomes) {
		return r.outcomes[i], nil
	}
	return lifecycle.ReviewDeliveryNoop, nil
}

func (r *retryReducer) callCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

func retryTestRun(id string) domain.ReviewRun {
	// A complete approved pass with no findings — the shape fork issue #539
	// reported: nothing else ever delivers it.
	return domain.ReviewRun{
		ID:               id,
		SessionID:        "mer-1",
		BatchID:          "batch-1",
		PRURL:            "pr1",
		TargetSHA:        "sha1",
		Status:           domain.ReviewRunComplete,
		Verdict:          domain.VerdictApproved,
		AutoInjectReview: true,
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// A verdict the worker could not take yet must be redelivered once the worker
// can take a nudge: first pass suppressed, retry pass delivers (fork issue
// #539). This is the startup pass shape; the submit-path shape is covered by
// TestSuppressedSubmitArmsDeliveryRetry below.
func TestSuppressedVerdictIsRedeliveredWhenWorkerTakesNudge(t *testing.T) {
	st := &fakeStore{
		batchRuns: []domain.ReviewRun{retryTestRun("run-1")},
		prs:       []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}},
	}
	reducer := &retryReducer{outcomes: []lifecycle.ReviewDeliveryOutcome{
		lifecycle.ReviewDeliveryNoop, // worker busy on the first pass
		lifecycle.ReviewDeliverySent, // workable on the retry pass
	}}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithDeliveryRetryDelay(5*time.Millisecond))

	if err := svc.RedeliverUndeliveredReviewRuns(context.Background()); err != nil {
		t.Fatalf("startup redelivery pass: %v", err)
	}
	if got := reducer.callCount(); got != 1 {
		t.Fatalf("first pass deliveries = %d, want 1", got)
	}
	waitFor(t, "retry pass to deliver the verdict", func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return len(st.batchRuns) == 1 && st.batchRuns[0].Status == domain.ReviewRunDelivered
	})
	if got := reducer.callCount(); got < 2 {
		t.Fatalf("retry pass never ran (deliveries = %d)", got)
	}
	st.mu.Lock()
	marks := st.markCalls
	st.mu.Unlock()
	if marks != 1 {
		t.Fatalf("delivery stamps = %d, want 1 (at-most-once)", marks)
	}
}

// The submit-time nudge is one shot: a worker busy at submission must still
// get the verdict later instead of polling `ao review ls` forever.
func TestSuppressedSubmitArmsDeliveryRetry(t *testing.T) {
	st := &fakeStore{
		ok:  true,
		run: domain.ReviewRun{ID: "run-1", SessionID: "mer-1", BatchID: "batch-1", PRURL: "pr1", TargetSHA: "sha1", Status: domain.ReviewRunRunning},
		prs: []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}},
	}
	reducer := &retryReducer{outcomes: []lifecycle.ReviewDeliveryOutcome{
		lifecycle.ReviewDeliveryNoop,
		lifecycle.ReviewDeliverySent,
	}}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithDeliveryRetryDelay(5*time.Millisecond))

	if _, err := svc.Submit(context.Background(), "mer-1", "run-1", domain.VerdictApproved, "approved body", nil); err != nil {
		t.Fatalf("submit: %v", err)
	}
	st.mu.Lock()
	delivered := st.run.Status == domain.ReviewRunDelivered
	st.mu.Unlock()
	if delivered {
		t.Fatalf("suppressed submit delivered immediately; want the retry to do it")
	}
	waitFor(t, "retry pass to deliver the suppressed verdict", func() bool {
		st.mu.Lock()
		defer st.mu.Unlock()
		return st.run.Status == domain.ReviewRunDelivered
	})
}

// A verdict whose PR head moved on is void: no delivery attempt, and the
// retry chain must not keep ticking on it.
func TestRedeliverSkipsStaleHead(t *testing.T) {
	st := &fakeStore{
		batchRuns: []domain.ReviewRun{retryTestRun("run-1")},
		prs:       []domain.PullRequest{{URL: "pr1", HeadSHA: "sha2"}},
	}
	reducer := &retryReducer{}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithDeliveryRetryDelay(5*time.Millisecond))

	if err := svc.RedeliverUndeliveredReviewRuns(context.Background()); err != nil {
		t.Fatalf("startup redelivery pass: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if got := reducer.callCount(); got != 0 {
		t.Fatalf("stale verdict delivered %d time(s), want 0", got)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.markCalls != 0 {
		t.Fatalf("stale verdict stamped delivered %d time(s), want 0", st.markCalls)
	}
}

// A gone worker stops the retry silently; its verdicts stay listed for the
// operator but no pass keeps nudging a shell.
func TestRedeliverSkipsGoneWorker(t *testing.T) {
	st := &fakeStore{
		batchRuns:      []domain.ReviewRun{retryTestRun("run-1")},
		prs:            []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}},
		sessionMissing: true,
	}
	reducer := &retryReducer{}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithDeliveryRetryDelay(5*time.Millisecond))

	if err := svc.RedeliverUndeliveredReviewRuns(context.Background()); err != nil {
		t.Fatalf("startup redelivery pass: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if got := reducer.callCount(); got != 0 {
		t.Fatalf("gone worker nudged %d time(s), want 0", got)
	}
}

// A terminated worker is the same stop as a gone one.
func TestRedeliverSkipsTerminatedWorker(t *testing.T) {
	st := &fakeStore{
		batchRuns:         []domain.ReviewRun{retryTestRun("run-1")},
		prs:               []domain.PullRequest{{URL: "pr1", HeadSHA: "sha1"}},
		sessionTerminated: true,
	}
	reducer := &retryReducer{}
	svc := New(nil, st, WithLifecycleReducer(reducer), WithDeliveryRetryDelay(5*time.Millisecond))

	if err := svc.RedeliverUndeliveredReviewRuns(context.Background()); err != nil {
		t.Fatalf("startup redelivery pass: %v", err)
	}
	time.Sleep(40 * time.Millisecond)
	if got := reducer.callCount(); got != 0 {
		t.Fatalf("terminated worker nudged %d time(s), want 0", got)
	}
}
