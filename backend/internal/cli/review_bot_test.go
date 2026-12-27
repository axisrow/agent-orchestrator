package cli

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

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
