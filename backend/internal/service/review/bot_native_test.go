package review

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	botservice "github.com/aoagents/agent-orchestrator/backend/internal/service/reviewbot"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

// Only the native process, remote gateway and existing worker are fixtures.
// Admission, scoped submit, SQLite checkpoints and routing are production code.
type mateFixture struct {
	reviewcore.Launcher
	store                                         *sqlite.Store
	service                                       *Service
	scope                                         bot.Scope
	target                                        bot.Target
	title                                         string
	stopAfterSubmit                               context.CancelFunc
	verdict                                       domain.ReviewVerdict
	original                                      bool
	authErr                                       error
	launches, posts, resolves, messages, cleanups atomic.Int32
}

func newMateFixture(t *testing.T) *mateFixture {
	t.Helper()
	t.Setenv(agentlaunch.StandaloneSandboxEnv, "bwrap")
	return &mateFixture{store: sqlitetest.MustOpen(t),
		scope:  bot.Scope{AppID: 1, ActorID: 2, RepositoryID: 3, InstallationID: 4, Repository: bot.PilotRepository, Login: "aomate"},
		target: bot.Target{Number: 42, RepoID: 3, HeadRepoID: 3, Head: strings.Repeat("a", 40), Base: strings.Repeat("b", 40), HeadRef: "work", BaseRef: "main", DefaultBranch: "main", Open: true}}
}

func (f *mateFixture) boot(ctx context.Context, t *testing.T, synthetic bool) *botservice.Service {
	t.Helper()
	f.service = New(reviewcore.New(reviewcore.Deps{Launcher: f, CheckStandaloneSandbox: func(_ context.Context, mode string) error {
		// Exercise the sign-in check independently of this host's namespace support.
		if mode != "bwrap" {
			return errors.New("sandbox unavailable")
		}
		return nil
	}}), f.store, WithStandalone(ctx, f.store, nil, t.TempDir(), 1))
	if synthetic {
		f.service.standalone.runner = f
	}
	x := botservice.LocalExecutor{Scope: f.scope, Store: f, Sender: f, Origins: []botservice.Origin{{
		Number: 42, Head: f.target.Head, Base: f.target.Base, SessionID: "executor", Branch: "work", Generation: "gen", Conversation: "thread",
	}}}
	svc, err := f.service.AttachBot(botservice.Config{Scope: f.scope, Publish: true}, f.store, f, x)
	if err != nil {
		t.Fatal(err)
	}
	return svc
}

func (f *mateFixture) Call(ctx context.Context, q bot.Request) (bot.Response, error) {
	if err := ctx.Err(); err != nil {
		return bot.Response{}, err
	}
	if q.Scope != f.scope {
		return bot.Response{}, bot.ErrDenied
	}
	switch q.Op {
	case "next":
		return bot.Response{}, nil
	case "target":
		r := bot.Response{Target: f.target}
		if q.Target.Valid(f.scope) && q.Target.Same(f.target) {
			r.Decision = bot.ReviewDecision{Head: q.Target.Head, ObservedAt: time.Unix(1000, 0), Origin: "collaborator", Reason: "approved_read_only", AllowSnapshot: true}
		}
		return r, nil
	case "snapshot":
		decision := bot.ReviewDecision{
			Head: q.Target.Head, ObservedAt: time.Unix(1000, 0),
			Origin: "collaborator", Reason: "approved_read_only", AllowSnapshot: true,
		}
		return bot.Response{Target: q.Target, Decision: decision, Snapshot: bot.Snapshot{Title: f.title, MergeBase: strings.Repeat("c", 40), Files: []bot.File{{Filename: "main.go", Changes: 1, Patch: "@@ -0,0 +1 @@\n+return x"}}}}, nil
	case "publish":
		if !q.Target.Same(f.target) || f.posts.Add(1) != 1 {
			return bot.Response{}, bot.ErrDenied
		}
		state := "APPROVED"
		if f.verdict == domain.VerdictChangesRequested {
			if q.Publication.Event != "REQUEST_CHANGES" || len(q.Publication.Findings) != 1 || q.Publication.Findings[0].Body != "[high] guard x" {
				return bot.Response{}, bot.ErrDenied
			}
			state = "CHANGES_REQUESTED"
		} else if q.Publication.Event != "APPROVE" || len(q.Publication.Findings) != 0 {
			return bot.Response{}, bot.ErrDenied
		}
		return bot.Response{Proof: bot.Proof{ID: "70", ActorID: f.scope.ActorID, Commit: q.Target.Head, State: state}}, nil
	}
	return bot.Response{}, bot.ErrDenied
}

func (f *mateFixture) Preflight(context.Context, domain.ReviewerHarness, string, ...domain.ReviewerInterfaceMode) error {
	return f.authErr
}
func (f *mateFixture) PreflightStandalone(context.Context, string) error { return f.authErr }
func (f *mateFixture) Destroy(context.Context, string) error             { f.cleanups.Add(1); return nil }
func (f *mateFixture) StopStandalone(context.Context, string, string, *reviewcore.LaunchResult) error {
	return nil
}
func (f *mateFixture) Spawn(context.Context, reviewcore.LaunchSpec) (reviewcore.LaunchResult, error) {
	f.launches.Add(1)
	return reviewcore.LaunchResult{}, errors.New("unexpected native spawn")
}

func (f *mateFixture) RunStandalone(ctx context.Context, _ string, j domain.StandaloneReview, input string, started func(string) error, submitted <-chan struct{}) (reviewcore.LaunchResult, error) {
	launch := reviewcore.LaunchResult{HandleID: "review-pr-" + j.LaunchID}
	if f.launches.Add(1) != 1 || j.Run.SessionID != "" || j.Run.AutoInjectReview || j.Run.Harness != domain.ReviewerClaudeCode || j.BotScope != f.scope.Key() || !strings.Contains(input, "+return x") || j.LaunchID == "" || j.Run.TargetSHA != f.target.Head || j.BaseSHA != f.target.Base || len(f.service.standalone.slots) != 1 {
		return launch, errors.New("wrong reviewer context")
	}
	if err := started(launch.HandleID); err != nil {
		return launch, err
	}
	result := SubmittedReview{RunID: j.Run.ID, Verdict: f.verdict, Body: `{"coverage":"complete","body":"summary"}`}
	if f.verdict == domain.VerdictChangesRequested {
		result.Findings = []domain.ReviewFinding{{Path: "main.go", Line: 1, Body: `{"severity":"high","evidence":"return x","body":"guard x"}`}}
	}
	if _, err := f.service.SubmitStandalone(ctx, "wrong", result); err == nil {
		return launch, errors.New("accepted different launch")
	}
	wrong := result
	wrong.RunID = "another"
	if _, err := f.service.SubmitStandalone(ctx, j.LaunchID, wrong); err == nil {
		return launch, errors.New("accepted different run")
	}
	wrong = result
	wrong.Body = `{"coverage":"incomplete","body":"bad"}`
	if _, err := f.service.SubmitStandalone(ctx, j.LaunchID, wrong); err == nil {
		return launch, errors.New("accepted incomplete evidence")
	}
	select {
	case <-submitted:
		return launch, errors.New("acknowledged invalid evidence")
	default:
	}
	for range 2 {
		if _, err := f.service.SubmitStandalone(ctx, j.LaunchID, result); err != nil {
			return launch, err
		}
	}
	select {
	case <-submitted:
	default:
		return launch, errors.New("missing ack")
	}
	saved, err := f.store.ListStandaloneReviews(ctx)
	if err != nil || len(saved) != 1 || saved[0].LaunchID != j.LaunchID || saved[0].HandleID != launch.HandleID {
		return launch, errors.New("private attempt missing")
	}
	visible, _ := json.Marshal(saved)
	if strings.Contains(string(visible), j.LaunchID) {
		return launch, errors.New("leaked launch id")
	}
	wrong = result
	wrong.Body = `{"coverage":"complete","body":"modified"}`
	if _, err := f.service.SubmitStandalone(ctx, j.LaunchID, wrong); err == nil {
		return launch, errors.New("changed submitted verdict")
	}
	if f.stopAfterSubmit != nil {
		f.stopAfterSubmit()
	}
	return launch, nil
}

func (f *mateFixture) PROwner(context.Context, string) (domain.SessionID, bool, error) {
	f.resolves.Add(1)
	return "executor", true, nil
}
func (f *mateFixture) GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error) {
	conversation := "thread"
	if !f.original {
		conversation = "another"
	}
	return domain.SessionRecord{ID: "executor", Kind: domain.KindWorker, AutoInjectReview: true, Activity: domain.Activity{State: domain.ActivityIdle},
		Metadata: domain.SessionMetadata{Branch: "work", RuntimeLaunchID: "gen", AgentSessionIDLaunchID: "gen", AgentSessionID: conversation}}, true, nil
}
func (f *mateFixture) ListPRsBySession(context.Context, domain.SessionID) ([]domain.PullRequest, error) {
	return []domain.PullRequest{{URL: f.scope.URL(42), Number: 42, SessionID: "executor", SourceBranch: "work", HeadSHA: f.target.Head, BaseSHA: f.target.Base}}, nil
}
func (f *mateFixture) SendSemantic(_ context.Context, id domain.SessionID, body, key string) error {
	if id != "executor" || key == "" || !strings.Contains(body, "guard x") || strings.Contains(body, "summary") {
		return errors.New("wrong destination or content")
	}
	f.messages.Add(1)
	return nil
}

func (f *mateFixture) runUntil(ctx context.Context, t *testing.T, b *botservice.Service, stop context.CancelFunc, phase string) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); b.Run(ctx) }()
	defer func() { stop(); <-done }()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		jobs, err := f.store.ListStandaloneReviews(t.Context())
		if err != nil || len(jobs) != 1 {
			t.Fatal(jobs, err)
		}
		if jobs[0].Phase == phase {
			return
		}
		if jobs[0].Phase == "blocked" {
			t.Fatal(jobs[0])
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("no phase", phase)
}

func TestReviewBotNativeScopedSubmitRestart(t *testing.T) {
	for _, tc := range []struct {
		name     string
		verdict  domain.ReviewVerdict
		original bool
		phase    string
		messages int32
	}{
		{"approved", domain.VerdictApproved, true, "complete", 0},
		{"changes", domain.VerdictChangesRequested, true, "complete", 1},
		{"reassigned", domain.VerdictChangesRequested, false, "blocked", 0},
		{"changed evidence", domain.VerdictChangesRequested, true, "superseded", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMateFixture(t)
			f.verdict, f.original = tc.verdict, tc.original
			ctx, stop := context.WithTimeout(t.Context(), 15*time.Second)
			defer stop()
			f.stopAfterSubmit = stop
			b := f.boot(ctx, t, true)
			job, err := f.service.RequestStandalone(ctx, f.scope.URL(42))
			if err != nil {
				t.Fatal(err)
			}
			again, err := f.service.BotCommand(ctx, f.scope.URL(42), bot.Review)
			if err != nil || again.Run.ID != job.Run.ID {
				t.Fatal(again, err)
			}
			b.Run(ctx)
			if f.launches.Load() != 1 || f.posts.Load() != 0 || ctx.Err() != context.Canceled {
				t.Fatal("failed to stop at submit", ctx.Err(), f.launches.Load(), f.posts.Load())
			}
			interrupted, err := f.store.ListStandaloneReviews(t.Context())
			if err != nil || len(interrupted) != 1 || interrupted[0].LaunchID == "" {
				t.Fatal(interrupted, err)
			}
			ctx2, stop2 := context.WithCancel(t.Context())
			defer stop2()
			f.stopAfterSubmit = nil
			if tc.phase == "superseded" {
				f.title = "new scope at the same head and base"
			}
			b = f.boot(ctx2, t, true)
			if _, err := f.service.SubmitStandalone(ctx2, interrupted[0].LaunchID, SubmittedReview{RunID: job.Run.ID, Verdict: domain.VerdictApproved, Body: "old"}); err == nil {
				t.Fatal("stale launch accepted after restart")
			}
			f.runUntil(ctx2, t, b, stop2, tc.phase)
			if tc.phase == "superseded" {
				if f.cleanups.Load() != 1 || f.posts.Load() != 0 || f.launches.Load() != 1 || f.messages.Load() != 0 || f.resolves.Load() != 0 {
					t.Fatal("used a verdict from changed evidence")
				}
				return
			}
			f.boot(t.Context(), t, true)
			again, err = f.service.BotCommand(t.Context(), f.scope.URL(42), bot.Review)
			if err != nil || again.Run.ID != job.Run.ID || again.Phase != tc.phase || again.Run.Verdict != tc.verdict || again.Run.GithubReviewID != "70" || again.HandleID != "" || again.LaunchID != "" {
				t.Fatal("replay", again, err)
			}
			if f.cleanups.Load() != 1 || f.posts.Load() != 1 || f.launches.Load() != 1 || f.messages.Load() != tc.messages || tc.verdict == domain.VerdictApproved && f.resolves.Load() != 0 {
				t.Fatal("unexpected effects", f.cleanups.Load(), f.launches.Load(), f.posts.Load(), f.resolves.Load(), f.messages.Load())
			}
		})
	}
}

func TestReviewBotNativeNoAuthNoLaunch(t *testing.T) {
	f := newMateFixture(t)
	f.authErr = ports.ErrChatAuthRequired
	f.boot(t.Context(), t, false)
	for _, sandbox := range []string{"", "unknown", "bwrap"} {
		t.Setenv(agentlaunch.StandaloneSandboxEnv, sandbox)
		_, err := f.service.RequestStandalone(t.Context(), f.scope.URL(42))
		if err == nil || sandbox == "bwrap" && !strings.Contains(err.Error(), "sign in") {
			t.Fatal(sandbox, err)
		}
	}
	jobs, err := f.store.ListStandaloneReviews(t.Context())
	if err != nil || len(jobs) != 0 || f.launches.Load() != 0 || f.posts.Load() != 0 {
		t.Fatal(jobs, err)
	}
}

func TestReviewBotNativeAuthLostAfterAdmission(t *testing.T) {
	f := newMateFixture(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	b := f.boot(ctx, t, true)
	if _, err := f.service.RequestStandalone(ctx, f.scope.URL(42)); err != nil {
		t.Fatal(err)
	}
	f.authErr = ports.ErrChatAuthRequired
	f.service.standalone.runner = f.service.engine
	f.runUntil(ctx, t, b, stop, "blocked")
	jobs, err := f.store.ListStandaloneReviews(t.Context())
	if err != nil || len(jobs) != 1 || !strings.Contains(jobs[0].Problem, "sign in") || f.launches.Load() != 0 || f.posts.Load() != 0 || f.resolves.Load() != 0 {
		t.Fatal(jobs, err)
	}
}
