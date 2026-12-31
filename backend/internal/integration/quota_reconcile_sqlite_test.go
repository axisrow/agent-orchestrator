package integration

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	activityobserver "github.com/aoagents/agent-orchestrator/backend/internal/observe/activity"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Fork issue #678 on real storage: the hook, the failed-turn observer, the
// reducer and the store, closed and reopened as after a daemon restart. Only
// what leaves the daemon is faked: the accepted delivery, the workspace head
// and the review service.

const quotaPRURL = "https://github.com/o/r/pull/7"

// quotaAgents gives the failed-turn observer a harness whose journal never
// shows a boundary, so its own reconciliation stays out of the way.
type quotaAgents struct{}

func (quotaAgents) Agent(domain.AgentHarness) (ports.Agent, bool) { return quotaAgent{}, true }

type quotaAgent struct{ stubAgent }

func (quotaAgent) LastTurnEnd(context.Context, string) (ports.TurnEnd, bool, error) {
	return ports.TurnEnd{}, false, nil
}

type quotaResumer struct{ sends []string }

func (r *quotaResumer) SendSemantic(_ context.Context, _ domain.SessionID, _, deliveryID string) error {
	r.sends = append(r.sends, deliveryID)
	return nil
}

type quotaStack struct {
	t       *testing.T
	root    string
	store   *sqlite.Store
	ws      *stubWorkspace
	mgr     *sessionmanager.Manager
	lcm     *lifecycle.Manager
	res     *quotaResumer
	head    ports.WorkspaceObservation
	retired int
}

// open builds the daemon's pieces over the database at root, which may already
// hold a previous run's facts.
func (s *quotaStack) open() {
	ctx := context.Background()
	dbDir := filepath.Join(s.root, "db")
	var store *sqlite.Store
	var err error
	if _, statErr := os.Stat(filepath.Join(dbDir, "ao.db")); statErr == nil {
		// A daemon restart opens the database the last run left.
		store, err = sqlite.Open(dbDir)
	} else {
		store, err = sqlitetest.Open(dbDir)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	if err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: "mer", Path: "/repo/mer", RegisteredAt: time.Now(),
		Config: domain.ProjectConfig{
			Worker:       domain.RoleOverride{Harness: domain.HarnessClaudeCode},
			Orchestrator: domain.RoleOverride{Harness: domain.HarnessClaudeCode},
		},
	}); err != nil {
		s.t.Fatal(err)
	}
	msg := &captureMessenger{}
	s.store = store
	// Synthetic managed identities are explicit, not the current default.
	accounts, err := store.ListAgentAccounts(ctx)
	if err != nil {
		s.t.Fatal(err)
	}
	if len(accounts) == 0 {
		for _, a := range []domain.AgentAccount{
			{ID: "quota-fixture-a", Provider: domain.AgentAccountProviderClaude, Home: "/synthetic/account-a", CreatedAt: time.Now()},
			{ID: "quota-fixture-b", Provider: domain.AgentAccountProviderClaude, Home: "/synthetic/account-b", CreatedAt: time.Now()},
			{ID: "quota-fixture-codex", Provider: domain.AgentAccountProviderCodex, Home: "/synthetic/account-codex", CreatedAt: time.Now()},
		} {
			if err := store.CreateAgentAccount(ctx, a); err != nil {
				s.t.Fatal(err)
			}
		}
	}
	s.lcm = lifecycle.New(store, msg,
		lifecycle.WithQuotaVerifier(lifecycle.NewSiblingQuotaEvidence(store, time.Now)),
		lifecycle.WithQuotaHeadSource(func(context.Context, domain.SessionRecord) (ports.WorkspaceObservation, error) {
			return s.head, nil
		}),
	)
	s.lcm.SetSemanticResumer(s.res)
	s.lcm.SetStaleReviewRetirer(func(context.Context, domain.SessionID) error {
		s.retired++
		return nil
	})
	s.mgr = sessionmanager.New(sessionmanager.Deps{
		Runtime: &stubRuntime{}, Agents: stubAgents{}, Workspace: s.ws, Store: store, Messenger: msg,
		Lifecycle: s.lcm, LookPath: func(string) (string, error) { return "/usr/bin/true", nil },
	})
	s.lcm.SetCompletionTerminator(s.mgr)
}

// poll is one tick of the production path: the observer lists the paused
// sessions and hands each to the reducer.
func (s *quotaStack) poll() {
	observer := activityobserver.NewTurnFailureObserver(s.store, s.lcm, quotaAgents{}, activityobserver.TurnFailureConfig{})
	if err := observer.Poll(context.Background()); err != nil {
		s.t.Fatal(err)
	}
}

// worker spawns a session the observer will list: a terminal transcript path
// and a gateway identity, as a launched Claude Code session has.
func (s *quotaStack) worker(branch string) domain.SessionRecord {
	return s.workerForAccount(branch, "quota-fixture-a")
}

func (s *quotaStack) workerForAccount(branch, account string) domain.SessionRecord {
	ctx := context.Background()
	sess, _, _, err := s.mgr.Spawn(ctx, ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Branch: branch, Prompt: "do it"})
	if err != nil {
		s.t.Fatal(err)
	}
	rec, ok, err := s.store.GetSession(ctx, sess.ID)
	if err != nil || !ok {
		s.t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	rec.Metadata.NativeTranscriptPath = "/native/" + string(sess.ID) + ".jsonl"
	rec.Metadata.ProviderBaseURL = "https://gw.example"
	rec.Metadata.ProviderModel = "synthetic-model"
	if account != "" {
		if err := s.store.BindSessionAgentAccount(ctx, rec.ID, domain.AgentAccountProviderClaude, account, rec.CreatedAt.Add(-time.Hour)); err != nil {
			s.t.Fatal(err)
		}
	}
	if err := s.store.UpdateSession(ctx, rec); err != nil {
		s.t.Fatal(err)
	}
	rec, _, _ = s.store.GetSession(ctx, sess.ID)
	return rec
}

// hook delivers one activity signal for the session's current launch.
func (s *quotaStack) hook(rec domain.SessionRecord, state domain.ActivityState, at time.Time, event string, failure *domain.TurnFailure) {
	if err := s.lcm.ApplyActivitySignal(context.Background(), rec.ID, ports.ActivitySignal{
		Valid: true, State: state, Timestamp: at, Event: event, LaunchID: rec.Metadata.RuntimeLaunchID, TurnFailure: failure,
	}); err != nil {
		s.t.Fatal(err)
	}
}

// observePR stores a pull request the way the SCM observer does: the row from
// a fetched observation, and the freshness cursor a successful poll advances.
// A zero seenAt is a row no poll has confirmed.
func (s *quotaStack) observePR(pr domain.PullRequest, seenAt time.Time) {
	ctx := context.Background()
	if seenAt.IsZero() {
		if err := s.store.WritePR(ctx, pr, nil, nil); err != nil {
			s.t.Fatal(err)
		}
		return
	}
	if err := s.store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		s.t.Fatal(err)
	}
	if !seenAt.IsZero() {
		if err := s.store.TouchPRSeen(ctx, pr.URL, seenAt); err != nil {
			s.t.Fatal(err)
		}
	}
}

func (s *quotaStack) receipt(id domain.SessionID) *domain.TurnReconcile {
	rec, ok, err := s.store.GetSession(context.Background(), id)
	if err != nil || !ok {
		s.t.Fatalf("GetSession: ok=%v err=%v", ok, err)
	}
	if rec.Metadata.TurnFailure == nil {
		return nil
	}
	return rec.Metadata.TurnFailure.Reconcile
}

// served spawns a sibling on the same gateway whose clean turn end after the
// interruption is the evidence the real verifier reads.
func (s *quotaStack) served(after time.Time) {
	sibling := s.worker("quota-sib")
	s.hook(sibling, domain.ActivityIdle, after, "stop", nil)
}

func newQuotaStack(t *testing.T, head string) *quotaStack {
	s := &quotaStack{t: t, root: t.TempDir(), ws: &stubWorkspace{}, res: &quotaResumer{}, head: ports.WorkspaceObservation{HeadSHA: head}}
	s.open()
	t.Cleanup(func() { _ = s.store.Close() })
	return s
}

// The interrupted worker resumes exactly once through the observer, on
// sibling evidence the real verifier reads from the real store, and a daemon
// restart (the database closed and reopened) neither repeats it nor loses the
// receipt. The worker, its worktree and its logs are untouched throughout.
func TestQuotaReconcileResumesOnceAcrossRealStoreRestart(t *testing.T) {
	s := newQuotaStack(t, "head-1")
	worker := s.worker("quota-w")
	failedAt := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Second)
	s.hook(worker, domain.ActivityWaitingInput, failedAt, "stop-failure", &domain.TurnFailure{
		At: failedAt, Source: domain.TurnFailureSourceHook, Class: "api_error", Code: 429,
		Reason: domain.TurnRefusalUsageLimit, ProviderCode: 1308, ResetAt: &failedAt,
	})
	s.observePR(domain.PullRequest{URL: quotaPRURL, SessionID: worker.ID, Number: 7, HeadSHA: "head-1"}, failedAt.Add(time.Second))
	// No sibling has been served since the reset: no evidence, no resume.
	s.poll()
	s.poll()
	if got := s.receipt(worker.ID); got != nil || len(s.res.sends) != 0 {
		t.Fatalf("resumed without quota evidence: sends=%v receipt=%+v", s.res.sends, got)
	}
	s.served(failedAt.Add(500 * time.Millisecond))
	s.poll()
	s.poll()
	if len(s.res.sends) != 1 {
		t.Fatalf("sends after two ticks = %v, want exactly one", s.res.sends)
	}
	if got := s.receipt(worker.ID); got == nil || got.Outcome != domain.TurnReconcileBlocked || got.AcceptedAt != nil {
		t.Fatalf("receipt = %+v, want an unconfirmed dispatch", got)
	}

	// Daemon restart.
	if err := s.store.Close(); err != nil {
		t.Fatal(err)
	}
	s.open()
	s.poll()
	s.poll()
	if len(s.res.sends) != 1 {
		t.Fatalf("a restart resent the resume: %v", s.res.sends)
	}
	if got := s.receipt(worker.ID); got == nil || got.AcceptedAt != nil {
		t.Fatalf("receipt did not survive the restart: %+v", got)
	}
	if rec, _, _ := s.store.GetSession(context.Background(), worker.ID); rec.IsTerminated || s.ws.destroyed != 0 {
		t.Fatalf("the worker or its worktree was removed: terminated=%v worktrees destroyed=%d", rec.IsTerminated, s.ws.destroyed)
	}
}

// A PR no poll confirmed, one closed without a merge, and a merge at another
// head than the worker's own each keep the turn from being called complete. A
// merge elsewhere at the worker's own head is a terminal receipt that retires
// the pending review without a model request or any cleanup.
func TestQuotaReconcileSCMOutcomesOnRealStore(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pr          domain.PullRequest
		seen        bool
		head        string
		wantOutcome string
	}{
		{"SCM state never confirmed waits", domain.PullRequest{URL: quotaPRURL, HeadSHA: "head-1"}, false, "head-1", ""},
		{"closed unmerged is not completion", domain.PullRequest{URL: quotaPRURL, Closed: true, HeadSHA: "head-1"}, true, "head-1", domain.TurnReconcilePRClosedUnmerged},
		{"merged at another head leaves work behind", domain.PullRequest{URL: quotaPRURL, Merged: true, MergeCommitSHA: "merge-1", HeadSHA: "head-9"}, true, "head-1", domain.TurnReconcileBlocked},
		{"merged externally at the worker's head", domain.PullRequest{URL: quotaPRURL, Merged: true, MergeCommitSHA: "merge-1", HeadSHA: "head-1"}, true, "head-1", domain.TurnReconcileMergedExternally},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newQuotaStack(t, tc.head)
			worker := s.worker("quota-w")
			failedAt := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Second)
			s.hook(worker, domain.ActivityWaitingInput, failedAt, "stop-failure", &domain.TurnFailure{
				At: failedAt, Source: domain.TurnFailureSourceHook, Class: "api_error", Code: 429,
				Reason: domain.TurnRefusalUsageLimit, ProviderCode: 1308, ResetAt: &failedAt,
			})
			pr := tc.pr
			pr.SessionID, pr.Number, pr.MergedAtProvider = worker.ID, 7, failedAt.Add(time.Millisecond)
			if tc.seen {
				s.observePR(pr, failedAt.Add(time.Second))
			} else {
				s.observePR(pr, time.Time{})
			}
			s.poll()
			s.poll()
			if len(s.res.sends) != 0 {
				t.Fatalf("sends = %v, want no model request", s.res.sends)
			}
			got := s.receipt(worker.ID)
			if tc.wantOutcome == "" {
				if got != nil {
					t.Fatalf("unproven state produced a decision: %+v", got)
				}
			} else if got == nil || got.Outcome != tc.wantOutcome {
				t.Fatalf("receipt = %+v, want %s", got, tc.wantOutcome)
			}
			wantRetired := 0
			if tc.wantOutcome == domain.TurnReconcileMergedExternally {
				wantRetired = 1
				if got.PRURL != quotaPRURL || got.HeadSHA != "head-1" || got.MergeCommitSHA != "merge-1" || got.ReviewRetiredAt == nil {
					t.Fatalf("receipt = %+v, want the exact merge with its review retired", got)
				}
			}
			if s.retired != wantRetired {
				t.Fatalf("reviews retired = %d, want %d", s.retired, wantRetired)
			}
			if rec, _, _ := s.store.GetSession(context.Background(), worker.ID); rec.IsTerminated || s.ws.destroyed != 0 {
				t.Fatalf("the worker or its worktree was removed: terminated=%v worktrees destroyed=%d", rec.IsTerminated, s.ws.destroyed)
			}
		})
	}
}

// What the user does with the interrupted session wins over the automatic
// resume: a prompt they submitted by hand, or stopping the session.
func TestQuotaReconcileUserActionsWinOnRealStore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		action func(s *quotaStack, worker domain.SessionRecord, failedAt time.Time)
	}{
		{"resumed by hand", func(s *quotaStack, worker domain.SessionRecord, failedAt time.Time) {
			s.hook(worker, domain.ActivityActive, failedAt.Add(time.Second), "user-prompt-submit", nil)
		}},
		{"stopped by the user", func(s *quotaStack, worker domain.SessionRecord, _ time.Time) {
			worker.IsTerminated = true
			if err := s.store.UpdateSession(context.Background(), worker); err != nil {
				s.t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newQuotaStack(t, "head-1")
			worker := s.worker("quota-w")
			failedAt := time.Now().UTC().Truncate(time.Millisecond).Add(-2 * time.Second)
			s.hook(worker, domain.ActivityWaitingInput, failedAt, "stop-failure", &domain.TurnFailure{
				At: failedAt, Source: domain.TurnFailureSourceHook, Class: "api_error", Code: 429,
				Reason: domain.TurnRefusalUsageLimit, ProviderCode: 1308, ResetAt: &failedAt,
			})
			tc.action(s, worker, failedAt)
			s.served(failedAt.Add(500 * time.Millisecond))
			s.poll()
			s.poll()
			if len(s.res.sends) != 0 {
				t.Fatalf("the turn was resumed after the user acted: %v", s.res.sends)
			}
		})
	}
}
