package autoreview

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
)

type fakeStore struct {
	session domain.SessionRecord
	project domain.ProjectRecord
	prs     []domain.PullRequest
	runs    []domain.ReviewRun
}

func (f *fakeStore) GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error) {
	return f.session, true, nil
}
func (f *fakeStore) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return []domain.SessionRecord{f.session}, nil
}
func (f *fakeStore) GetProject(context.Context, string) (domain.ProjectRecord, bool, error) {
	return f.project, true, nil
}
func (f *fakeStore) ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error) {
	return f.prs, nil
}
func (f *fakeStore) ListReviewRunsBySession(context.Context, domain.SessionID) ([]domain.ReviewRun, error) {
	return f.runs, nil
}

type fakeTrigger struct {
	observedURL, observedHead string
	calls                     int
	harness                   domain.ReviewerHarness
	result                    reviewcore.TriggerResult
}

func (f *fakeTrigger) TriggerAuto(_ context.Context, _ domain.SessionID, harness domain.ReviewerHarness) (reviewcore.TriggerResult, error) {
	f.calls++
	f.harness = harness
	if f.result.Reviews != nil || f.result.Runs != nil || f.result.SkipReason != "" {
		return f.result, nil
	}
	return reviewcore.TriggerResult{Created: true}, nil
}

func (f *fakeTrigger) TriggerAutoObserved(ctx context.Context, id domain.SessionID, harness domain.ReviewerHarness, url, head string) (reviewcore.TriggerResult, error) {
	f.observedURL, f.observedHead = url, head
	return f.TriggerAuto(ctx, id, harness)
}

func TestEvaluateSessionEligibility(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name       string
		mutate     func(*fakeStore)
		want       bool
		wantReason string
	}{
		{name: "eligible", want: true},
		{name: "disabled", mutate: func(f *fakeStore) { f.session.AutoReviewEnabled = false }},
		{name: "non-worker", mutate: func(f *fakeStore) { f.session.Kind = domain.KindOrchestrator }},
		{name: "active", mutate: func(f *fakeStore) { f.session.Activity.State = domain.ActivityActive }},
		{name: "idle less than threshold", mutate: func(f *fakeStore) { f.session.Activity.LastActivityAt = now.Add(-59 * time.Second) }},
		{name: "waiting input", mutate: func(f *fakeStore) { f.session.Activity.State = domain.ActivityWaitingInput }},
		{name: "blocked", mutate: func(f *fakeStore) { f.session.Activity.State = domain.ActivityBlocked }},
		{name: "terminated", mutate: func(f *fakeStore) { f.session.IsTerminated = true }},
		{name: "draft", wantReason: "draft_pr", mutate: func(f *fakeStore) { f.prs[0].Draft = true }},
		{name: "draft failed current head does not retry", wantReason: "draft_pr", mutate: func(f *fakeStore) {
			f.prs[0].Draft = true
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now}}
		}},
		{name: "closed", mutate: func(f *fakeStore) { f.prs[0].Closed = true }},
		{name: "merged", mutate: func(f *fakeStore) { f.prs[0].Merged = true }},
		{name: "missing head", mutate: func(f *fakeStore) { f.prs[0].HeadSHA = "" }},
		{name: "no PR", mutate: func(f *fakeStore) { f.prs = nil }},
		{name: "approved current head", mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: now}}
		}},
		{name: "changes requested current head", mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now}}
		}},
		{name: "new head after changes requested", want: true, mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "old", Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now}}
		}},
		{name: "failed current head retries under limit", want: true, mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{
				{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now},
				{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(time.Second)},
			}
		}},
		{name: "failed current head stops after three auto retries", mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{
				{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now},
				{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(time.Second)},
				{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now.Add(2 * time.Second)},
			}
		}},
		{name: "manual failures do not spend the auto retry budget", want: true, mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{
				{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerManual, CreatedAt: now},
				{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerManual, CreatedAt: now.Add(time.Second)},
				{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerManual, CreatedAt: now.Add(2 * time.Second)},
			}
		}},
		{name: "cancelled current head waits for new commit", mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunCancelled, CreatedAt: now}}
		}},
		{name: "new head after cancelled review", want: true, mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "old", Status: domain.ReviewRunCancelled, CreatedAt: now}}
		}},
		{name: "another reviewer still running on the current head at the default cap", mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerClaudeCode, Status: domain.ReviewRunRunning, CreatedAt: now}}
		}},
		{name: "current head covered by another reviewer with a raised cap", want: true, mutate: func(f *fakeStore) {
			f.project.Config.MaxReviewersPerHead = 2
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerClaudeCode, Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, TriggerSource: domain.ReviewTriggerAgent, CreatedAt: now}}
		}},
		{name: "failed pass by another reviewer leaves the current head due", want: true, mutate: func(f *fakeStore) {
			f.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerClaudeCode, Status: domain.ReviewRunFailed, CreatedAt: now}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{
				session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.AgentHarness("codex"), AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
				project: domain.ProjectRecord{ID: "p1"},
				prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			}
			if tt.mutate != nil {
				tt.mutate(store)
			}
			trigger := &fakeTrigger{}
			result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
			if err != nil {
				t.Fatal(err)
			}
			if result.Triggered != tt.want || (trigger.calls == 1) != tt.want {
				t.Fatalf("triggered=%v calls=%d, want %v (reason=%s)", result.Triggered, trigger.calls, tt.want, result.Reason)
			}
			if tt.wantReason != "" && result.Reason != tt.wantReason {
				t.Fatalf("reason=%q, want %q", result.Reason, tt.wantReason)
			}
			if tt.want && trigger.harness != domain.ReviewerCodex {
				t.Fatalf("harness=%q, want codex", trigger.harness)
			}
		})
	}
}

func TestEvaluateSessionDraftReadinessTransitions(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Draft: true}},
	}
	trigger := &fakeTrigger{}
	coordinator := New(store, trigger, Config{Clock: func() time.Time { return now }})
	for _, sha := range []string{"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "cccccccccccccccccccccccccccccccccccccccc"} {
		store.prs[0].HeadSHA = sha
		result, err := coordinator.EvaluateSession(context.Background(), "s1")
		if err != nil || result.Triggered || result.Reason != "draft_pr" || trigger.calls != 0 {
			t.Fatalf("draft %s: result=%+v calls=%d err=%v", sha, result, trigger.calls, err)
		}
	}
	store.prs[0].Draft = false
	result, err := coordinator.EvaluateSession(context.Background(), "s1")
	if err != nil || !result.Triggered || trigger.calls != 1 {
		t.Fatalf("ready same SHA: result=%+v calls=%d err=%v", result, trigger.calls, err)
	}
	store.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "cccccccccccccccccccccccccccccccccccccccc", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved}}
	result, err = coordinator.EvaluateSession(context.Background(), "s1")
	if err != nil || result.Triggered || result.Reason != "already_approved" || trigger.calls != 1 {
		t.Fatalf("repeated evaluation: result=%+v calls=%d err=%v", result, trigger.calls, err)
	}
	store.prs[0].Draft = true
	for _, sha := range []string{"cccccccccccccccccccccccccccccccccccccccc", "dddddddddddddddddddddddddddddddddddddddd"} {
		store.prs[0].HeadSHA = sha
		result, err = coordinator.EvaluateSession(context.Background(), "s1")
		if err != nil || result.Triggered || result.Reason != "draft_pr" || trigger.calls != 1 {
			t.Fatalf("draft again %s: result=%+v calls=%d err=%v", sha, result, trigger.calls, err)
		}
	}
}

// Auto review skips a session whose reviewer is only the fallback guess: no
// session preference or config, no project reviewers, and a worker agent that
// is not a supported reviewer. Nothing selected a reviewer, so nothing
// launches silently (#463).
func TestEvaluateSessionSkipsImplicitReviewerFallback(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessAgy, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
	}
	trigger := &fakeTrigger{}
	result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if result.Triggered || trigger.calls != 0 {
		t.Fatalf("triggered=%v calls=%d, want a skip (reason=%s)", result.Triggered, trigger.calls, result.Reason)
	}
	if result.Reason != "implicit_reviewer_fallback" {
		t.Fatalf("reason=%q, want implicit_reviewer_fallback", result.Reason)
	}
}

// A session-selected reviewer still launches auto review for an unmapped
// worker agent.
func TestEvaluateSessionLaunchesSelectedReviewerForUnmappedWorker(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessAgy, ReviewerHarness: domain.ReviewerCodex, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
	}
	trigger := &fakeTrigger{}
	result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Triggered || trigger.calls != 1 || trigger.harness != domain.ReviewerCodex {
		t.Fatalf("triggered=%v calls=%d harness=%q (reason=%s), want a codex pass", result.Triggered, trigger.calls, trigger.harness, result.Reason)
	}
}

// A head that another reviewer already covered is not due for the automatic
// reviewer while the per-head cap leaves no slot. Planning only knows this
// harness's runs, so without the cap check the engine refused the second
// reviewer and the sweep logged that refusal every minute.
func TestEvaluateSessionSkipsHeadCoveredByAnotherReviewerAtCap(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.AgentHarness("codex"), AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
		runs:    []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerClaudeCode, Status: domain.ReviewRunComplete, Verdict: domain.VerdictChangesRequested, TriggerSource: domain.ReviewTriggerAgent, CreatedAt: now}},
	}
	trigger := &fakeTrigger{}
	result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if result.Triggered || result.Reason != "reviewer_limit_reached" || trigger.calls != 0 {
		t.Fatalf("got %+v after %d trigger calls, want a skip that never reaches the trigger", result, trigger.calls)
	}
}

func TestExistingHeadReasonCapsFailedAutoRetriesPerHead(t *testing.T) {
	prURL := "pr1"
	tests := []struct {
		name string
		runs []domain.ReviewRun
		want string
	}{
		{
			name: "two failed auto runs do not block",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
			},
			want: "",
		},
		{
			name: "three failed auto runs hit the retry limit",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
			},
			want: "failed_same_sha_retry_limit",
		},
		{
			name: "other sha does not count",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "old", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "old", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "old", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerAuto, Status: domain.ReviewRunFailed},
			},
			want: "",
		},
		{
			name: "manual failures do not count",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerManual, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerManual, Status: domain.ReviewRunFailed},
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Harness: domain.ReviewerCodex, TriggerSource: domain.ReviewTriggerManual, Status: domain.ReviewRunFailed},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := existingHeadReason(tt.runs, prURL, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); got != tt.want {
				t.Fatalf("existingHeadReason() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEvaluateSessionRoutesSoleRunningReviewThroughEngine(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name    string
		draft   bool
		sha     string
		harness domain.ReviewerHarness
		calls   int
		reason  string
	}{
		{name: "ready current head", sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", harness: domain.ReviewerClaudeCode, calls: 1, reason: "review_running"},
		{name: "draft current head", draft: true, sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", harness: domain.ReviewerClaudeCode, calls: 1, reason: "review_running"},
		{name: "draft older head", draft: true, sha: "old", harness: domain.ReviewerClaudeCode, calls: 1, reason: "review_running"},
		{name: "draft legacy harness older head", draft: true, sha: "old", calls: 1, reason: "review_running"},
		{name: "draft other harness", draft: true, sha: "old", harness: domain.ReviewerOpenCodeV2, reason: "draft_pr"},
	}
	for _, tt := range tests {
		for _, status := range []domain.ReviewRunStatus{domain.ReviewRunRunning} {
			t.Run(tt.name+"/"+string(status), func(t *testing.T) {
				running := domain.ReviewRun{PRURL: "pr1", TargetSHA: tt.sha, Harness: tt.harness, Status: status, CreatedAt: now}
				store := &fakeStore{
					session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
					project: domain.ProjectRecord{ID: "p1"},
					prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Draft: tt.draft}},
					runs:    []domain.ReviewRun{running},
				}
				trigger := &fakeTrigger{result: reviewcore.TriggerResult{
					Reviews: reviewcore.PlanAuto(store.prs, store.runs),
					Runs:    []domain.ReviewRun{running},
				}}
				result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
				if err != nil {
					t.Fatal(err)
				}
				if trigger.calls != tt.calls || result.Triggered || result.Reason != tt.reason {
					t.Fatalf("result=%+v calls=%d, want %d calls and %s", result, trigger.calls, tt.calls, tt.reason)
				}
			})
		}
	}
}

func TestEvaluateSessionReportsCancelledAfterStaleRunningReconciliation(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		draft  bool
		sha    string
		reason string
	}{
		{name: "ready current head", sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", reason: "cancelled_same_sha"},
		{name: "draft current head", draft: true, sha: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", reason: "cancelled_same_sha"},
		{name: "draft older head", draft: true, sha: "old", reason: "planner_up_to_date"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{
				session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
				project: domain.ProjectRecord{ID: "p1"},
				prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Draft: tt.draft}},
				runs:    []domain.ReviewRun{{PRURL: "pr1", TargetSHA: tt.sha, Harness: domain.ReviewerClaudeCode, Status: domain.ReviewRunRunning}},
			}
			cancelled := store.runs[0]
			cancelled.Status = domain.ReviewRunCancelled
			trigger := &fakeTrigger{result: reviewcore.TriggerResult{
				Reviews: reviewcore.PlanAuto(store.prs, []domain.ReviewRun{cancelled}),
				Runs:    []domain.ReviewRun{cancelled},
			}}
			result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
			if err != nil {
				t.Fatal(err)
			}
			if trigger.calls != 1 || result.Triggered || result.Reason != tt.reason {
				t.Fatalf("result=%+v calls=%d, want reconciled %s", result, trigger.calls, tt.reason)
			}
		})
	}
}

func TestExistingHeadReasonReviewerKillReArmsAutoReview(t *testing.T) {
	prURL := "pr1"
	base := time.Date(2026, 9, 30, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name string
		runs []domain.ReviewRun
		want string
	}{
		{
			name: "reviewer kill re-arms the same sha",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunCancelled, Body: domain.ReviewRunCancelledByKill, CreatedAt: base},
			},
			want: "",
		},
		{
			name: "user cancel keeps its veto",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunCancelled, Body: "cancelled by user", CreatedAt: base},
			},
			want: "cancelled_same_sha",
		},
		{
			name: "newest cancel decides: user cancel after kill stays blocked",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunCancelled, Body: domain.ReviewRunCancelledByKill, CreatedAt: base},
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunCancelled, Body: "cancelled by user", CreatedAt: base.Add(time.Minute)},
			},
			want: "cancelled_same_sha",
		},
		{
			name: "newest cancel decides: kill after user cancel re-arms",
			runs: []domain.ReviewRun{
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunCancelled, Body: "cancelled by user", CreatedAt: base},
				{PRURL: prURL, TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunCancelled, Body: domain.ReviewRunCancelledByKill, CreatedAt: base.Add(time.Minute)},
			},
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := existingHeadReason(tt.runs, prURL, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); got != tt.want {
				t.Fatalf("existingHeadReason() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestEvaluateSessionReviewerHarnessPrecedence(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name     string
		session  domain.ReviewerHarness
		project  domain.ReviewerHarness
		worker   domain.AgentHarness
		expected domain.ReviewerHarness
		// non-empty: nothing launches; evaluate skips with this reason
		skip string
	}{
		{name: "session wins", session: domain.ReviewerOpenCodeV2, project: domain.ReviewerClaudeCode, worker: domain.AgentHarness("codex"), expected: domain.ReviewerOpenCodeV2},
		{name: "project fallback", project: domain.ReviewerOpenCodeV2, worker: domain.AgentHarness("codex"), expected: domain.ReviewerOpenCodeV2},
		{name: "safe worker inheritance", worker: domain.HarnessCodex, expected: domain.ReviewerCodex},
		// No one selected a reviewer for an unmapped worker: the fallback guess
		// no longer launches silently, it skips (#463).
		{name: "reviewer-capable worker without a selection skips", worker: domain.AgentHarness("kimi"), skip: "implicit_reviewer_fallback"},
		{name: "non-reviewer worker without a selection skips", worker: domain.AgentHarness("goose"), skip: "implicit_reviewer_fallback"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{
				session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: tt.worker, ReviewerHarness: tt.session, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
				project: domain.ProjectRecord{ID: "p1"},
				prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			}
			if tt.project != "" {
				store.project.Config.Reviewers = []domain.ReviewerConfig{{Harness: tt.project}}
			}
			trigger := &fakeTrigger{}
			result, err := New(store, trigger, Config{Clock: func() time.Time { return now }}).EvaluateSession(context.Background(), "s1")
			if err != nil {
				t.Fatalf("result=%+v err=%v", result, err)
			}
			if tt.skip != "" {
				if result.Triggered || trigger.calls != 0 || result.Reason != tt.skip {
					t.Fatalf("result=%+v calls=%d, want skip %q", result, trigger.calls, tt.skip)
				}
				return
			}
			if !result.Triggered {
				t.Fatalf("result=%+v", result)
			}
			if trigger.harness != tt.expected {
				t.Fatalf("harness=%q, want %q", trigger.harness, tt.expected)
			}
		})
	}
}

type notifyingTrigger struct {
	called chan domain.SessionID
}

func (f *notifyingTrigger) TriggerAuto(_ context.Context, id domain.SessionID, _ domain.ReviewerHarness) (reviewcore.TriggerResult, error) {
	f.called <- id
	return reviewcore.TriggerResult{Created: true}, nil
}

// pushTrigger records push-driven triggers. TriggerAuto answering Created:true
// satisfies Trigger; TriggerAutoPush records the passed local heads.
type pushTrigger struct {
	fakeTrigger
	mu      sync.Mutex
	calls   int
	head    map[string]string
	harness domain.ReviewerHarness
	seen    chan struct{}
}

func (f *pushTrigger) TriggerAutoPush(_ context.Context, _ domain.SessionID, harness domain.ReviewerHarness, localHeads map[string]string) (reviewcore.TriggerResult, error) {
	f.mu.Lock()
	f.calls++
	f.harness = harness
	f.head = localHeads
	f.mu.Unlock()
	if f.seen != nil {
		f.seen <- struct{}{}
	}
	return reviewcore.TriggerResult{Created: true}, nil
}

func (f *pushTrigger) record() (int, map[string]string, domain.ReviewerHarness) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.head, f.harness
}

// TestNudgeTriggersWithoutIdleGate proves the push-driven path starts a review
// for a worker that is still Active — the sweep's idle gate does not apply to
// a push — and that the trigger plans against the pushed local head, not the
// stale stored PR head.
func TestNudgeTriggersWithoutIdleGate(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		// Not idle at all: today's sweep would skip this session.
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessCodex, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}},
		project: domain.ProjectRecord{ID: "p1"},
		// Stored PR head is the previous, already-reviewed SHA.
		prs:  []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "oldsha", SourceBranch: "ao/s1/topic"}},
		runs: []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "oldsha", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved, CreatedAt: now}},
	}
	trigger := &pushTrigger{fakeTrigger: fakeTrigger{}, seen: make(chan struct{}, 4)}
	coordinator := New(store, trigger, Config{Clock: func() time.Time { return now }})
	coordinator.Start(context.Background())

	coordinator.Nudge("s1", "ao/s1/topic", "newsha")
	select {
	case <-trigger.seen:
	case <-time.After(2 * time.Second):
		t.Fatal("push-driven evaluation never triggered")
	}
	calls, head, harness := trigger.record()
	if calls != 1 {
		t.Fatalf("TriggerAutoPush calls = %d, want 1", calls)
	}
	if head["ao/s1/topic"] != "newsha" {
		t.Fatalf("local heads = %v, want the pushed sha", head)
	}
	if harness != domain.ReviewerCodex {
		t.Fatalf("harness = %q, want codex", harness)
	}
}

// Draft pushes must not launch work even if the worker is active and the
// local pushed head differs from the last SCM snapshot.
func TestDraftPushDoesNotAutoReview(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessCodex, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "oldsha", SourceBranch: "br", Draft: true}},
		runs:    []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "newsha", Status: domain.ReviewRunFailed, TriggerSource: domain.ReviewTriggerAuto, CreatedAt: now}},
	}
	trigger := &pushTrigger{}
	coordinator := New(store, trigger, Config{Clock: func() time.Time { return now }})
	result, err := coordinator.evaluate(context.Background(), "s1", map[string]string{"br": "newsha"}, true)
	calls, _, _ := trigger.record()
	if err != nil || result.Triggered || result.Reason != "draft_pr" || calls != 0 {
		t.Fatalf("draft push: result=%+v calls=%d err=%v", result, calls, err)
	}
}

// TestNudgeHonorsDisabledGate proves the push path keeps the enabled and kind
// gates: a disabled or non-worker session is never triggered by a push.
func TestNudgeHonorsDisabledGate(t *testing.T) {
	now := time.Date(2026, 11, 8, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		mutate func(*fakeStore)
	}{
		{name: "disabled", mutate: func(f *fakeStore) { f.session.AutoReviewEnabled = false }},
		{name: "non-worker", mutate: func(f *fakeStore) { f.session.Kind = domain.KindOrchestrator }},
		{name: "terminated", mutate: func(f *fakeStore) { f.session.IsTerminated = true }},
		{name: "no heads to plan against", mutate: func(f *fakeStore) { f.prs = nil }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeStore{
				session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessCodex, AutoReviewEnabled: true},
				project: domain.ProjectRecord{ID: "p1"},
				prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", SourceBranch: "br"}},
			}
			if tt.mutate != nil {
				tt.mutate(store)
			}
			trigger := &pushTrigger{fakeTrigger: fakeTrigger{}}
			coordinator := New(store, trigger, Config{Clock: func() time.Time { return now }})
			coordinator.Start(context.Background())
			coordinator.Nudge("s1", "br", "newsha")
			// The evaluation runs on its own goroutine; give it a beat, then
			// assert nothing fired.
			time.Sleep(50 * time.Millisecond)
			if calls, _, _ := trigger.record(); calls != 0 {
				t.Fatalf("TriggerAutoPush calls = %d, want 0", calls)
			}
		})
	}
}

func TestCoordinatorPeriodicallyEvaluatesPersistedFacts(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessCodex, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
	}
	trigger := &notifyingTrigger{called: make(chan domain.SessionID, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	done := New(store, trigger, Config{Clock: func() time.Time { return now }, SweepInterval: time.Millisecond}).Start(ctx)

	select {
	case id := <-trigger.called:
		if id != "s1" {
			t.Fatalf("triggered session = %q, want s1", id)
		}
	case <-time.After(time.Second):
		t.Fatal("periodic coordinator sweep did not evaluate persisted facts")
	}

	cancel()
	<-done
}

func TestObservedReadyWakeUsesNormalReviewGate(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityActive, LastActivityAt: now}},
		project: domain.ProjectRecord{ID: "p1"},
		prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Mergeability: domain.MergeMergeable, Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Draft: true}},
	}
	trigger := &fakeTrigger{}
	c := New(store, trigger, Config{Clock: func() time.Time { return now }})
	bcast := cdc.NewBroadcaster()
	defer bcast.Subscribe(c.ObservePR)()
	bcast.Publish(cdc.Event{Seq: 1, SessionID: "s1", Type: cdc.EventPRUpdated, Payload: []byte(`{"url":"pr1","state":"draft"}`)})
	if len(c.observedPending) != 0 {
		t.Fatal("draft wake queued")
	}
	ready := cdc.Event{Seq: 2, SessionID: "s1", Type: cdc.EventPRUpdated, Payload: []byte(`{"url":"pr1","state":"open","headSha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","ci":"pending"}`)}
	// A misleading Ready hint cannot override the durable draft/active gate.
	bcast.Publish(ready)
	c.runObserved(context.Background())
	if trigger.calls != 0 {
		t.Fatal("hint bypassed normal gate")
	}
	store.prs[0].Draft = false
	bcast.Publish(ready)
	c.runObserved(context.Background())
	if trigger.calls != 0 {
		t.Fatal("Ready wake bypassed active/idle gate")
	}
	store.session.Activity = domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}
	for range 100 {
		bcast.Publish(ready)
	}
	if len(c.observedPending) != 1 {
		t.Fatal("repeated Ready not coalesced")
	}
	c.runObserved(context.Background())
	if trigger.calls != 1 || trigger.observedURL != "pr1" || trigger.observedHead != store.prs[0].HeadSHA {
		t.Fatalf("Ready same-head review calls=%d target=%q head=%q", trigger.calls, trigger.observedURL, trigger.observedHead)
	}
	store.runs = []domain.ReviewRun{{PRURL: "pr1", TargetSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Status: domain.ReviewRunComplete, Verdict: domain.VerdictApproved}}
	bcast.Publish(ready)
	c.runObserved(context.Background())
	if trigger.calls != 1 {
		t.Fatal("current approved head was reviewed again")
	}
}

func TestObservedAndSweepRejectUnverifiedReviewStart(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		mutate func(*fakeStore)
	}{
		{"malformed head", func(s *fakeStore) { s.prs[0].HeadSHA = "not-a-git-object" }},
		{"unknown mergeability", func(s *fakeStore) { s.prs[0].Mergeability = "" }},
		{"review-only worker", func(s *fakeStore) { s.session.ReviewOnly = true }},
		{"QA role", func(s *fakeStore) { s.session.Metadata.TaskRole = domain.TaskRoleQA }},
		{"foreign PR owner", func(s *fakeStore) { s.prs[0].SessionID = "other" }},
		{"duplicate identity", func(s *fakeStore) { s.prs = append(s.prs, s.prs[0]) }},
		{"draft", func(s *fakeStore) { s.prs[0].Draft = true }},
		{"conflict", func(s *fakeStore) { s.prs[0].Mergeability = domain.MergeConflicting }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeStore{
				session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
				project: domain.ProjectRecord{ID: "p1"},
				prs:     []domain.PullRequest{{URL: "pr1", SessionID: "s1", Number: 1, HeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Mergeability: domain.MergeBlocked}},
			}
			tc.mutate(store)
			trigger := &fakeTrigger{}
			c := New(store, trigger, Config{Clock: func() time.Time { return now }})
			c.ObservePR(cdc.Event{Seq: 1, SessionID: "s1", Type: cdc.EventPRUpdated, Payload: []byte(`{"url":"pr1","state":"open"}`)})
			c.runObserved(context.Background())
			if err := c.Sweep(context.Background()); err != nil {
				t.Fatal(err)
			}
			if trigger.calls != 0 {
				t.Fatalf("unverified head/worker triggered %d times", trigger.calls)
			}
		})
	}
}

func TestObservedWakeDoesNotSubstituteSiblingPR(t *testing.T) {
	now := time.Date(2026, 8, 5, 12, 0, 0, 0, time.UTC)
	store := &fakeStore{
		session: domain.SessionRecord{ID: "s1", ProjectID: "p1", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, AutoReviewEnabled: true, Activity: domain.Activity{State: domain.ActivityIdle, LastActivityAt: now.Add(-time.Minute)}},
		project: domain.ProjectRecord{ID: "p1"},
		prs: []domain.PullRequest{
			{URL: "pr1", SessionID: "s1", Number: 1, HeadSHA: "malformed", Mergeability: domain.MergeBlocked},
			{URL: "pr2", SessionID: "s1", Number: 2, HeadSHA: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Mergeability: domain.MergeUnstable},
		},
	}
	trigger := &fakeTrigger{}
	c := New(store, trigger, Config{Clock: func() time.Time { return now }})
	c.ObservePR(cdc.Event{Seq: 1, SessionID: "s1", Type: cdc.EventPRUpdated, Payload: []byte(`{"url":"pr1","state":"open"}`)})
	c.runObserved(context.Background())
	if trigger.calls != 0 {
		t.Fatal("unverified PR wake substituted sibling")
	}
	c.ObservePR(cdc.Event{Seq: 2, SessionID: "s1", Type: cdc.EventPRUpdated, Payload: []byte(`{"url":"pr2","state":"open"}`)})
	c.runObserved(context.Background())
	if trigger.calls != 1 || trigger.observedURL != "pr2" || trigger.observedHead != store.prs[1].HeadSHA {
		t.Fatalf("wrong observed target: %+v", trigger)
	}
}
