package cli

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	svc "github.com/aoagents/agent-orchestrator/backend/internal/service/reviewbot"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	bot "github.com/aoagents/agent-orchestrator/backend/pkg/reviewbot"
)

type botTargetOnly struct{}

func (botTargetOnly) Call(_ context.Context, q bot.Request) (bot.Response, error) {
	if q.Op != "target" {
		return bot.Response{}, bot.ErrDenied
	}
	return bot.Response{Target: bot.Target{Number: q.Target.Number, RepoID: q.Scope.RepositoryID, HeadRepoID: 9, Base: strings.Repeat("a", 40), Head: strings.Repeat("b", 40), BaseRef: "main", DefaultBranch: "main", HeadRef: "worker", Open: true}}, nil
}

func TestReviewBotCLIWithoutProjectOrWorker(t *testing.T) {
	cfg := setReviewEnv(t)
	store := sqlitetest.MustOpen(t)
	svcReview := reviewsvc.New(reviewcore.New(reviewcore.Deps{}), store)
	scope := bot.Scope{AppID: 1, InstallationID: 2, RepositoryID: 3, ActorID: 4, Login: "test-app", Repository: bot.PilotRepository}
	_, err := svcReview.AttachBot(svc.Config{Scope: scope}, store, botTargetOnly{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.Default(), nil, httpd.APIDeps{Reviews: svcReview}, httpd.ControlDeps{}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	type response struct {
		Jobs []domain.StandaloneReview
		Bot  domain.ReviewBotStatus
	}
	call := func(args ...string) response {
		t.Helper()
		stdout, stderr, err := executeCLI(t, aliveDeps(), append([]string{"review", "standalone", "--json"}, args...)...)
		if err != nil {
			t.Fatal(err, stderr)
		}
		var r response
		if json.Unmarshal([]byte(stdout), &r) != nil || !r.Bot.Enabled || r.Bot.Publish {
			t.Fatal(stdout)
		}
		return r
	}
	url := scope.URL(42)
	if len(call(url, "--bot", "pause").Bot.Paused) != 1 || len(call(url, "--bot", "resume").Bot.Paused) != 0 {
		t.Fatal("pause state")
	}
	// An unconfigured daemon must not schedule a fresh native launch.
	if _, _, err := executeCLI(t, aliveDeps(), "review", "standalone", "--json", url, "--bot", "review"); err == nil || len(call().Jobs) != 0 {
		t.Fatal("accepted a fresh review without a native runtime")
	}
	// Replay the existing queued revision. Control operations and dedup do
	// not require signing in again or invoking a reviewer.
	target, err := (botTargetOnly{}).Call(t.Context(), bot.Request{Op: "target", Scope: scope, Target: bot.Target{Number: 42}})
	if err != nil {
		t.Fatal(err)
	}
	job := domain.StandaloneReview{BotScope: scope.Key(), Phase: "queued", BaseSHA: target.Target.Base, Run: domain.ReviewRun{ID: "queued", PRURL: url, TargetSHA: target.Target.Head}}
	state, err := json.Marshal(map[string]any{"Meta": map[string]any{"queued": map[string]any{"Target": target.Target}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SaveReviewBot(t.Context(), scope.Key(), state, []domain.StandaloneReview{job}); err != nil {
		t.Fatal(err)
	}
	full := call(url, "--bot", "full review")
	if len(full.Jobs) != 1 || full.Jobs[0].BotMode != "full" || full.Jobs[0].Run.SessionID != "" || full.Jobs[0].Run.AutoInjectReview {
		t.Fatal(full.Jobs)
	}
	if call(url).Jobs[0].Run.ID != full.Jobs[0].Run.ID {
		t.Fatal("different queue")
	}
	if r := call(); len(r.Jobs) != 1 || r.Jobs[0].Phase != "queued" {
		t.Fatal(r)
	}
	if call(url, "--bot", "cancel").Jobs[0].Phase != "cancelled" {
		t.Fatal("cancel")
	}
	for _, args := range [][]string{{"--bot", "review"}, {"https://github.com/OrchestratorInc/agent-orchestrator/pull/42", "--bot", "review"}, {url, "--bot", "merge"}} {
		if _, _, err := executeCLI(t, aliveDeps(), append([]string{"review", "standalone"}, args...)...); err == nil {
			t.Fatal(args)
		}
	}
}

type mateCLIGateway struct {
	botTargetOnly
	posts atomic.Int32
}

func (g *mateCLIGateway) Call(ctx context.Context, q bot.Request) (bot.Response, error) {
	switch q.Op {
	case "next":
		return bot.Response{}, nil
	case "snapshot":
		decision := bot.ReviewDecision{
			Head: q.Target.Head, ObservedAt: time.Unix(1000, 0),
			Origin: "collaborator", Reason: "approved_read_only", AllowSnapshot: true,
		}
		return bot.Response{Target: q.Target, Decision: decision, Snapshot: bot.Snapshot{MergeBase: strings.Repeat("c", 40), Files: []bot.File{
			{Filename: "src/Пример файла.go", Patch: "@@ -0,0 +1 @@\n+fixed", Changes: 1},
		}}}, nil
	case "publish", "retry":
		if g.posts.Add(1) != 1 || q.Publication.Event != "APPROVE" || q.Target.Head != strings.Repeat("b", 40) || q.Target.Base != strings.Repeat("a", 40) {
			return bot.Response{}, bot.ErrDenied
		}
		return bot.Response{Proof: bot.Proof{ID: "70", State: "APPROVED", Commit: q.Target.Head, ActorID: q.Scope.ActorID}}, nil
	}
	return g.botTargetOnly.Call(ctx, q)
}

// Drive the bot from Cobra through the loopback router, native launch, scoped
// submission and publication receipt. There is no worker or ordinary publisher.
func TestReviewBotNativeCLI(t *testing.T) {
	cfg := setReviewEnv(t)
	dir := t.TempDir()
	engine, terminal := standaloneCLIEngine(t, cfg, dir)
	store := sqlitetest.MustOpen(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reviews := reviewsvc.New(engine, store, reviewsvc.WithStandalone(ctx, store, nil, dir, 1))
	scope := bot.Scope{AppID: 1, InstallationID: 2, RepositoryID: 9, ActorID: 4, Login: "test-app", Repository: bot.PilotRepository}
	gateway := &mateCLIGateway{}
	queue, err := reviews.AttachBot(svc.Config{Scope: scope, Publish: true}, store, gateway, nil)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.Default(), nil, httpd.APIDeps{Reviews: reviews}, httpd.ControlDeps{}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	url := scope.URL(42)
	request := func() error {
		_, _, err := executeCLI(t, aliveDeps(), "review", "standalone", url, "--bot", "review", "--json")
		return err
	}
	t.Setenv(agentlaunch.StandaloneSandboxEnv, "")
	if err := request(); err == nil || terminal.authChecks.Load() != 0 {
		t.Fatal("unconfined request reached the harness")
	}
	t.Setenv(agentlaunch.StandaloneSandboxEnv, "bwrap")
	terminal.signedOut.Store(true)
	if err := request(); err == nil || !strings.Contains(err.Error(), "sign in") {
		t.Fatal("missing sign-in did not block admission", err)
	}
	if jobs, err := store.ListStandaloneReviews(ctx); err != nil || len(jobs) != 0 || len(terminal.launched) != 0 {
		t.Fatal(jobs, err)
	}
	terminal.signedOut.Store(false)
	for range 2 {
		if err := request(); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); queue.Run(ctx) }()
	defer func() { cancel(); <-done }()
	select {
	case pane := <-terminal.launched:
		id := pane.Env[envStandaloneReviewRunID]
		launch := pane.Env["AO_RUNTIME_LAUNCH_ID"]
		argv := strings.Join(pane.Argv, " ")
		if id == "" || launch == "" || pane.Env["AO_GITHUB_TOKEN"] != "" || pane.Env["AO_SESSION_ID"] != "" || !strings.Contains(argv, "--standalone-sandbox") || !strings.Contains(argv, "--permission-mode default") {
			t.Fatal("wrong AO Mate launch scope")
		}
		task, err := os.ReadFile(pane.Env["AO_REVIEW_TASK_FILE"])
		if err != nil || !strings.Contains(string(task), "ao review submit --run "+id) || !strings.Contains(string(task), `"coverage":"complete"`) || !strings.Contains(string(task), "+fixed") {
			t.Fatal("missing scoped evidence prompt", err)
		}
		t.Setenv(envStandaloneReviewRunID, id)
		t.Setenv("AO_RUNTIME_LAUNCH_ID", launch)
		submit := func(coverage string) error {
			deps := aliveDeps()
			deps.In = strings.NewReader(`{"coverage":"` + coverage + `","body":"checked"}`)
			_, _, err := executeCLI(t, deps, "review", "submit", "--run", id, "--verdict", "approved", "--body", "-")
			return err
		}
		if submit("incomplete") == nil || gateway.posts.Load() != 0 {
			t.Fatal("incomplete submit accepted")
		}
		if err = submit("complete"); err != nil {
			t.Fatal(err)
		}
		t.Setenv(envStandaloneReviewRunID, "")
		t.Setenv("AO_RUNTIME_LAUNCH_ID", "")
	case <-time.After(15 * time.Second):
		t.Fatal("no native launch")
	}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		jobs, err := store.ListStandaloneReviews(ctx)
		if err != nil || len(jobs) != 1 || jobs[0].Phase == "blocked" {
			t.Fatal(jobs, err)
		}
		if jobs[0].Phase != "complete" {
			time.Sleep(10 * time.Millisecond)
			continue
		}
		terminal.signedOut.Store(true)
		if err := request(); err != nil {
			t.Fatal("saved result requires a second sign-in", err)
		}
		out, _, err := executeCLI(t, aliveDeps(), "review", "standalone", "--json")
		var listed struct{ Jobs []domain.StandaloneReview }
		if err != nil || json.Unmarshal([]byte(out), &listed) != nil || len(listed.Jobs) != 1 || listed.Jobs[0].Run.GithubReviewID != "70" || listed.Jobs[0].GithubCommentID != "" ||
			listed.Jobs[0].Phase != "complete" || listed.Jobs[0].Routing != "not required" || len(terminal.launched) != 0 || gateway.posts.Load() != 1 {
			t.Fatal("unexpected replay", out, err)
		}
		if sessions, err := store.ListAllSessions(ctx); err != nil || len(sessions) != 0 {
			t.Fatal("unexpected session", err)
		}
		if projects, err := store.ListProjects(ctx); err != nil || len(projects) != 0 {
			t.Fatal("unexpected project", err)
		}
		return
	}
	t.Fatal("no publication receipt")
}
