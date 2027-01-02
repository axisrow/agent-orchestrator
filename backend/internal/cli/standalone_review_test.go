package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/reviewer"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/runtimeselect"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/envfilter"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

// Intercept only the terminal boundary. The registry, provider selection,
// Claude Code adapter, pre-launch hooks and command are the production ones.
type standaloneTerminal struct {
	runtimeselect.Runtime
	launched   chan ports.RuntimeConfig
	destroyed  chan string
	authChecks atomic.Int32
	signedOut  atomic.Bool
}

func (r *standaloneTerminal) AuthStatus(_ context.Context, h domain.ReviewerHarness) (ports.AgentAuthStatus, bool, error) {
	if h != domain.ReviewerClaudeCode {
		return ports.AgentAuthStatusUnauthorized, true, nil
	}
	r.authChecks.Add(1)
	if r.signedOut.Load() {
		return ports.AgentAuthStatusUnauthorized, true, nil
	}
	return ports.AgentAuthStatusAuthorized, true, nil
}
func (r *standaloneTerminal) Create(_ context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	r.launched <- cfg
	return ports.RuntimeHandle{ID: "ptyhost-v1:" + string(cfg.SessionID)}, nil
}
func (r *standaloneTerminal) Destroy(_ context.Context, h ports.RuntimeHandle) error {
	r.destroyed <- h.ID
	return nil
}
func (*standaloneTerminal) IsChildAlive(context.Context, ports.RuntimeHandle) (bool, error) {
	return true, nil
}
func (*standaloneTerminal) IsExactSupervisedProcessAlive(context.Context, ports.RuntimeHandle, ports.SupervisedProcessRef) (bool, error) {
	return true, nil
}
func (*standaloneTerminal) HasSupervisedProcessRecord(context.Context, ports.RuntimeHandle) (bool, error) {
	return true, nil
}

func TestStandaloneReviewGitHubAccess(t *testing.T) {
	for _, tc := range []struct {
		name, token string
		status      int
		want        string
	}{
		{"signed out", "", 0, "gh auth login"},
		{"expired", "invalid-fixture", http.StatusUnauthorized, "gh auth login"},
		{"forbidden", "limited-fixture", http.StatusForbidden, "access to this pull request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setReviewEnv(t)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 0 || r.Method != http.MethodGet || r.URL.Path != "/repos/o/r/pulls/42" {
					t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				http.Error(w, `{"message":"sensitive-fixture"}`, tc.status)
			}))
			defer api.Close()
			provider, err := github.NewProvider(github.ProviderOptions{RESTBase: api.URL, Token: github.StaticTokenSource(tc.token), SkipTokenPreflight: true})
			if err != nil {
				t.Fatal(err)
			}
			store, err := sqlite.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			svc := reviewsvc.New(reviewcore.New(reviewcore.Deps{}), store, reviewsvc.WithReviewPublisher(provider), reviewsvc.WithStandalone(t.Context(), store, provider, t.TempDir(), 1))
			srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.Default(), nil, httpd.APIDeps{Reviews: svc}, httpd.ControlDeps{}))
			defer srv.Close()
			writeRunFileFor(t, cfg, srv)
			_, stderr, err := executeCLI(t, aliveDeps(), "review", "pr", "https://github.com/o/r/pull/42", "--mode", "standalone")
			if ExitCode(err) != 1 || !strings.Contains(err.Error(), tc.want) || strings.Contains(stderr+err.Error(), "-fixture") {
				t.Fatalf("unexpected access error: %v %s", err, stderr)
			}
			if jobs, err := svc.ListStandalone(t.Context()); err != nil || len(jobs) != 0 {
				t.Fatalf("rejected request created a job: %v, %v", jobs, err)
			}
		})
	}
}

// Both entry points use the same real native registry with a synthetic terminal.
func standaloneCLIEngine(t *testing.T, cfg testConfig, dir string) (*reviewcore.Engine, *standaloneTerminal) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("AO_REVIEW_WORKER_SESSION_ID", "")
	t.Setenv(envStandaloneReviewRunID, "")
	binary := "claude"
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	if err := os.WriteFile(filepath.Join(home, binary), []byte("synthetic"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", home)
	registry, err := reviewer.NewResolver()
	if err != nil {
		t.Fatal(err)
	}
	terminal := &standaloneTerminal{launched: make(chan ports.RuntimeConfig, 4), destroyed: make(chan string, 8)}
	engine := reviewcore.New(reviewcore.Deps{
		Launcher: reviewcore.NewLauncher(registry, terminal, dir, reviewcore.WithAgentAuth(terminal), reviewcore.WithRunFilePath(cfg.runFile)),
		CheckStandaloneSandbox: func(ctx context.Context, mode string) error {
			if mode == "bwrap" {
				return nil // The terminal is simulated on all platforms.
			}
			return agentlaunch.CheckStandaloneSandbox(ctx, mode)
		},
		ProviderEntries: func(context.Context) []agentcreds.GatewayEntry {
			return []agentcreds.GatewayEntry{
				{Scope: agentcreds.GatewayScopeProject, ProjectID: "other", BaseURL: "https://other.invalid"},
				{Scope: agentcreds.GatewayScopeApp, BaseURL: agentlaunch.StandaloneGateway, Token: "model-fixture"},
			}
		},
	})
	return engine, terminal
}

// Exercise Cobra, the daemon router, SQLite, the native launcher, reviewer
// submit and the GitHub REST adapter without a session manager or live token.
func TestStandaloneReviewCLI(t *testing.T) {
	cfg := setReviewEnv(t)
	t.Setenv(agentlaunch.StandaloneSandboxEnv, "")
	dir := t.TempDir()
	engine, terminal := standaloneCLIEngine(t, cfg, dir)
	t.Setenv("AO_GITHUB_TOKEN", "daemon-publish-fixture")
	const url = "https://github.com/o/r/pull/42"
	var head atomic.Value
	head.Store(strings.Repeat("a", 40))
	base := strings.Repeat("b", 40)
	var posts atomic.Int32
	var denyPost atomic.Bool
	var lookups atomic.Int32
	var published atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer daemon-publish-fixture" {
			t.Error("missing daemon publication credential")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/repos/o/r/pulls/42":
			fmt.Fprintf(w, `{"number":42,"state":"open","html_url":%q,"head":{"sha":%q},"base":{"repo":{"full_name":"O/R"},"sha":%q}}`, url, head.Load(), base)
		case r.URL.Path == "/repos/o/r/compare/"+base+"..."+head.Load().(string):
			fmt.Fprint(w, `{"files":[{"filename":"src/Пример файла.go ","changes":1,"patch":"@@ -0,0 +1 @@\n+fixed"}]}`)
		case r.URL.Path == "/user" && r.Method == http.MethodGet:
			http.Error(w, "Resource not accessible by integration", http.StatusForbidden)
		case r.URL.Path == "/graphql" && r.Method == http.MethodPost:
			fmt.Fprint(w, `{"data":{"viewer":{"login":"github-actions[bot]","databaseId":123}}}`)
		case r.URL.Path == "/repos/o/r/issues/42/comments" && r.Method == http.MethodPost:
			posts.Add(1)
			var req map[string]string
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req) != 1 {
				t.Errorf("expected a single conversation comment body: %v", err)
			}
			body := req["body"]
			for _, part := range []string{"Review summary", "ao-review-run:", base, head.Load().(string)} {
				if !strings.Contains(body, part) {
					t.Errorf("missing %q in %s", part, body)
				}
			}
			switch {
			case denyPost.Swap(false):
				http.Error(w, `{"message":"sensitive-fixture"}`, http.StatusForbidden)
			case strings.Contains(body, "APPROVED"):
				fmt.Fprintf(w, `{"id":%d}`, 10+posts.Load())
			case strings.Contains(body, "CHANGES_REQUESTED") && strings.Contains(body, "src/Пример файла.go :1") && strings.Contains(body, "handle error"):
				published.Store(body)
				http.Error(w, "lost response", http.StatusBadGateway)
			default:
				t.Errorf("missing verdict or findings: %s", body)
			}
		case r.URL.Path == "/repos/o/r/issues/42/comments" && r.Method == http.MethodGet:
			if lookups.Add(1) == 1 {
				fmt.Fprintf(w, `[{"id":10,"user":{"login":"other","id":456},"body":%q}]`, published.Load())
				return
			}
			fmt.Fprintf(w, `[{"id":12,"user":{"login":"github-actions[bot]","id":123},"body":%q}]`, published.Load())
		default:
			t.Errorf("unexpected provider call %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	provider, err := github.NewProvider(github.ProviderOptions{RESTBase: api.URL, GraphQLURL: api.URL + "/graphql", Token: github.EnvTokenSource{EnvVars: []string{"AO_GITHUB_TOKEN"}}, SkipTokenPreflight: true})
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	svc := reviewsvc.New(engine, store, reviewsvc.WithReviewPublisher(provider), reviewsvc.WithStandalone(t.Context(), store, provider, dir, 1))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.Default(), nil, httpd.APIDeps{Reviews: svc}, httpd.ControlDeps{}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	checkQueueConfig := func(want bool) {
		t.Helper()
		res, err := srv.Client().Get(srv.URL + "/api/v1/reviews/standalone")
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var queue struct {
			Configured *bool `json:"isolatedLaunchConfigured"`
		}
		if err := json.NewDecoder(res.Body).Decode(&queue); err != nil || queue.Configured == nil || *queue.Configured != want {
			t.Fatalf("expected isolatedLaunchConfigured=%t, status=%d, err=%v", want, res.StatusCode, err)
		}
	}
	call := func(args ...string) []domain.StandaloneReview {
		t.Helper()
		stdout, stderr, err := executeCLI(t, aliveDeps(), append([]string{"review", "standalone", "--json"}, args...)...)
		if err != nil {
			t.Fatalf("%v %s", err, stderr)
		}
		if strings.Contains(stdout, "daemon-publish-fixture") || strings.Contains(stdout, "launchId") || strings.Contains(stdout, "\"attempt\"") {
			t.Fatal("private launch leaked")
		}
		var res struct{ Jobs []domain.StandaloneReview }
		if err := json.Unmarshal([]byte(stdout), &res); err != nil || len(res.Jobs) == 0 {
			t.Fatalf("invalid response %s", stdout)
		}
		return res.Jobs
	}
	wait := func(phase string) []domain.StandaloneReview {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			jobs := call()
			if jobs[0].Phase == phase {
				return jobs
			}
			if jobs[0].Phase == "blocked" {
				t.Fatalf("blocked %+v", jobs[0])
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("job timed out")
		return nil
	}
	submit := func(id, verdict string, comments ...string) ports.RuntimeConfig {
		t.Helper()
		var pane ports.RuntimeConfig
		select {
		case pane = <-terminal.launched:
		case <-time.After(5 * time.Second):
			t.Fatalf("no native launch: %+v", call())
		}
		env := pane.Env
		if env[envStandaloneReviewRunID] != id || env["AO_REVIEW_WORKER_SESSION_ID"] != "" || env["AO_PROJECT_ID"] != "" || env["AO_SESSION_ID"] != "" || env["AO_RUNTIME_LAUNCH_ID"] == "" || env["AO_RUN_FILE"] != cfg.runFile || env["ANTHROPIC_API_KEY"] != "" || env["ANTHROPIC_BASE_URL"] != agentlaunch.StandaloneGateway || env["HOME"] != agentlaunch.RealUserHome() {
			t.Fatal("wrong standalone auth or launch context")
		}
		argv := strings.Join(pane.Argv, " ")
		for _, want := range []string{"agent-process supervise", "--standalone-sandbox", "--permission-mode default", "--session-id", "Bash(git push:*)", "Bash(gh pr merge:*)", "Edit", "Write", "Bash(gh:*)", "Bash(git:*)", "task.md"} {
			if !strings.Contains(argv, want) {
				t.Fatalf("missing reviewer argument %s", want)
			}
		}
		if strings.Contains(argv, "Bash(gh pr view:*)") || strings.Contains(argv, "Bash(printf:*)") || strings.Contains(argv, "--bare") || strings.Contains(argv, "bypassPermissions") || strings.Contains(argv, "+fixed") {
			t.Fatal("unsafe reviewer launch")
		}
		taskFile := filepath.Join(pane.WorkspacePath, "prompts", "requests", id, id, "task.md")
		if env["AO_REVIEW_TASK_FILE"] != taskFile || env["AO_GITHUB_TOKEN"] != "" {
			t.Fatal("wrong credential or task scope")
		}
		task, err := os.ReadFile(taskFile)
		if err != nil || !strings.Contains(string(task), "+fixed") || !strings.Contains(string(task), base) || !strings.Contains(string(task), head.Load().(string)) || !strings.Contains(string(task), "ao review submit --run "+id) || !strings.Contains(string(task), "--comment-path '<file>'") || strings.Contains(string(task), "--session") {
			t.Fatalf("bad task %s %v", task, err)
		}
		t.Setenv(envStandaloneReviewRunID, id)
		t.Setenv("AO_RUNTIME_LAUNCH_ID", env["AO_RUNTIME_LAUNCH_ID"])
		defer t.Setenv(envStandaloneReviewRunID, "")
		for _, cmd := range [][]string{{"trigger", "worker-1"}, {"pr", url, "--mode", "own"}, {"standalone", url}} {
			if _, _, err := executeCLI(t, aliveDeps(), append([]string{"review"}, cmd...)...); ExitCode(err) != 2 {
				t.Fatalf("reviewer started another review %v: %v", cmd, err)
			}
		}
		for _, bad := range [][]string{{"--session", "unrelated", "--run", id}, {"--run", "unrelated"}} {
			args := append([]string{"review", "submit", "--body", "-", "--verdict", "approved"}, bad...)
			if _, _, err := executeCLI(t, aliveDeps(), args...); err == nil {
				t.Fatalf("accepted %v", args)
			}
		}
		deps := aliveDeps()
		deps.In = strings.NewReader("Review summary")
		args := append([]string{"review", "submit", "--run", id, "--verdict", verdict, "--body", "-"}, comments...)
		out, stderr, err := executeCLI(t, deps, args...)
		if err != nil || !strings.Contains(out, "recorded "+verdict) {
			t.Fatalf("submit failed %s %s %v", out, stderr, err)
		}
		return pane
	}
	checkQueueConfig(false)
	if _, _, err := executeCLI(t, aliveDeps(), "review", "pr", url, "--mode", "standalone"); ExitCode(err) != 1 || !strings.Contains(err.Error(), "AO_STANDALONE_REVIEW_SANDBOX=bwrap") {
		t.Fatalf("missing isolation did not block admission: %v", err)
	}
	if jobs, err := svc.ListStandalone(t.Context()); err != nil || len(jobs) != 0 || terminal.authChecks.Load() != 0 {
		t.Fatal("checked the harness or queued a job without isolation")
	}
	t.Setenv(agentlaunch.StandaloneSandboxEnv, "bwrap")
	checkQueueConfig(runtime.GOOS == "linux" && runtime.GOARCH == "amd64")
	if _, stderr, err := executeCLI(t, aliveDeps(), "review", "pr", url, "--mode", "standalone"); err != nil {
		t.Fatalf("request failed %s %v", stderr, err)
	}
	id := call()[0].Run.ID
	if got := call("https://github.com/O/R/pull/42")[0].Run.ID; got != id {
		t.Fatal("duplicate job")
	}
	first := submit(id, "approved")
	approved := wait("complete")[0]
	if approved.GithubCommentID != "11" || approved.GithubCommentURL != url+"#issuecomment-11" || approved.Run.PublishState != "published" {
		t.Fatalf("missing approval comment %+v", approved)
	}
	if got := <-terminal.destroyed; got != "ptyhost-v1:"+string(first.SessionID) {
		t.Fatalf("removed unrelated pane %q", got)
	}
	if _, err := os.Stat(first.WorkspacePath); !os.IsNotExist(err) {
		t.Fatal("private workspace left behind")
	}
	if approved.Run.Verdict != "approved" || approved.Run.GithubReviewState != "" || approved.Run.GithubReviewID != "" || approved.Run.SessionID != "" || approved.Routing != "not required" || approved.BaseSHA != base {
		t.Fatalf("bad self review %+v", approved)
	}
	head.Store(strings.Repeat("c", 40))
	second := call(url)[0].Run.ID
	if second == id {
		t.Fatal("stale job reused")
	}
	next := submit(second, "changes_requested", "--comment-path", "src/Пример файла.go ", "--comment-line", "1", "--comment-body", "handle error")
	if first.SessionID == next.SessionID || first.WorkspacePath == next.WorkspacePath {
		t.Fatal("reused reviewer")
	}
	if j := wait("blocked")[0]; j.Run.PublishState != domain.ReviewPublishUncertain || j.GithubCommentID != "" || posts.Load() != 2 {
		t.Fatalf("accepted another author's copy or reposted after a lost response: %+v", j)
	}
	probes := terminal.authChecks.Load()
	call(url)
	jobs := wait("complete")
	if len(jobs) != 2 || jobs[1].Phase != "superseded" || jobs[0].Run.ID != second || jobs[0].Run.GithubReviewID != "" || jobs[0].GithubCommentID != "12" || !strings.Contains(jobs[0].Routing, "blocked") || terminal.authChecks.Load() != probes || lookups.Load() != 2 {
		t.Fatalf("bad results %+v", jobs)
	}
	call(url)
	stdout, _, err := executeCLI(t, aliveDeps(), "review", "standalone")
	if err != nil || !strings.Contains(stdout, "src/Пример файла.go :1 handle error") || !strings.Contains(stdout, url+"#issuecomment-12") || !strings.Contains(stdout, url+"#issuecomment-11") {
		t.Fatalf("bad display %s %v", stdout, err)
	}
	if sessions, err := store.ListAllSessions(t.Context()); err != nil || len(sessions) != 0 || posts.Load() != 2 {
		t.Fatalf("sessions=%v calls=%d posts=%d err=%v", sessions, terminal.authChecks.Load(), posts.Load(), err)
	}

	head.Store(strings.Repeat("d", 40))
	terminal.signedOut.Store(true)
	_, _, err = executeCLI(t, aliveDeps(), "review", "pr", url, "--mode", "standalone")
	if ExitCode(err) != 1 || !strings.Contains(err.Error(), "sign in to Claude Code") || len(call()) != 2 || len(terminal.launched) != 0 {
		t.Fatalf("signed-out user must get sign-in guidance before queueing: %v", err)
	}
	terminal.signedOut.Store(false)
	denyPost.Store(true)
	third := call(url)[0].Run.ID
	submit(third, "approved")
	blocked := wait("blocked")[0]
	if blocked.Problem != "" || blocked.Run.Verdict != "approved" || blocked.Run.PublishState != "failed" || !strings.Contains(blocked.Run.PublishError, "cannot post the PR comment") || strings.Contains(blocked.Run.PublishError, "sensitive-fixture") {
		t.Fatalf("lost verdict or unsafe publication error: %+v", blocked)
	}
	// Reposting a definitively rejected comment must not need a model login.
	t.Setenv(agentlaunch.StandaloneSandboxEnv, "")
	terminal.signedOut.Store(true)
	checks := terminal.authChecks.Load()
	call(url)
	retried := wait("complete")[0]
	if retried.Run.ID != third || retried.GithubCommentID != "14" || retried.Run.PublishError != "" || terminal.authChecks.Load() != checks || posts.Load() != 4 {
		t.Fatalf("expected a publication-only retry: %+v", retried)
	}
}

func TestStandalonePRModeBypassesWorkerPath(t *testing.T) {
	cfg := setReviewEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"jobs":[{"phase":"queued","run":{"id":"r1"}}]}`)
	writeRunFileFor(t, cfg, srv)
	const url = "https://github.com/o/r/pull/42"
	stdout, _, err := executeCLI(t, aliveDeps(), "review", "pr", url, "--mode", "standalone")
	if err != nil || !strings.Contains(stdout, "r1") || capture.method != "POST" || capture.path != "/api/v1/reviews/standalone" {
		t.Fatalf("request %+v %v %s", capture, err, stdout)
	}
	for _, args := range [][]string{{"pr", url, "--mode", "standalone", "--no-takeover"}, {"standalone", "42"}, {"standalone", url, url}} {
		capture.path = ""
		if _, _, err := executeCLI(t, aliveDeps(), append([]string{"review"}, args...)...); err == nil || strings.HasPrefix(capture.path, "/api/") {
			t.Fatalf("accepted %v", args)
		}
	}
}

func TestStandaloneReviewerPermissionHook(t *testing.T) {
	setReviewEnv(t)
	t.Setenv(envStandaloneReviewRunID, "run-1")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", "launch-1")
	t.Setenv("AO_REVIEW_WORKER_SESSION_ID", "")
	const command = "printf '%s' 'Looks good' | ao review submit --run run-1 --verdict approved --body -"
	const evidence = `printf '%s' '{"coverage":"complete","body":"summary"}' | ao review submit --run run-1 --verdict changes_requested --body - --comment-path 'src/Имя файла.go' --comment-line 1 --comment-body '{"severity":"high","evidence":"return x","body":"guard x"}'`
	finding := func(path string) string {
		return strings.Replace(command, "approved", "changes_requested", 1) + " --comment-path " + path + " --comment-line 1 --comment-body 'fix'"
	}
	for _, tc := range []struct{ command, want string }{
		{command, "allow"},
		{evidence, "allow"},
		{strings.Replace(evidence, "run-1", "run-2", 1), "deny"},
		{finding("file.go"), "allow"},
		{finding("'file.go'"), "allow"},
		{finding("'src/Пример с пробелами/文件.go'"), "allow"},
		{finding(`'docs/it'\''s ready.md'`), "allow"},
		{finding("''"), "deny"},
		{finding("src/file name.go"), "deny"},
		{finding("'src/file\nname.go'"), "deny"},
		{finding("$(id)"), "deny"},
		{finding("'src/'$(id)'file.go'"), "deny"},
		{finding("'file'; git push; echo 'x'"), "deny"},
		{finding("\"$(id)\""), "deny"},
		{strings.Replace(command, "run-1", "run-2", 1), "deny"},
		{strings.Replace(command, "--run", "--session worker-1 --run", 1), "deny"},
		{command + " && git push", "deny"},
		{"ao review submit --session worker-1 --run run-1 --started --review-session review-1 --launch launch-1", "deny"},
		{strings.Replace(command, "approved", "changes_requested", 1), "deny"},
		{command + " --comment-path file.go --comment-line 1 --comment-body 'extra'", "deny"},
		{"gh pr merge 42", "deny"},
		{"git commit -am fix", "deny"},
	} {
		payload := fmt.Sprintf(`{"tool_name":"Bash","tool_input":{"command":%q}}`, tc.command)
		out, _, err := executeCLI(t, Deps{In: strings.NewReader(payload)}, "hooks", "claude-code", "permission-request")
		var res claudePermissionHookOutput
		if err != nil || json.Unmarshal([]byte(out), &res) != nil || res.HookSpecificOutput.Decision.Behavior != tc.want {
			t.Errorf("command %q: %s %v", tc.command, out, err)
		}
	}
}

func TestStandaloneReviewerRefusesUnconfinedChild(t *testing.T) {
	t.Setenv(envStandaloneReviewRunID, "standalone")
	out, _, err := executeCLI(t, aliveDeps(), "agent-process", "supervise", "--session", "review-test", "--launch", "launch", "--", "unconfined")
	if err == nil || !strings.Contains(err.Error(), "sandbox") || out != "" {
		t.Fatalf("standalone child without confinement: %q %v", out, err)
	}
}

func TestStandaloneReviewerChildCredentials(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	t.Setenv(envStandaloneReviewRunID, "standalone")
	t.Setenv("AO_GITHUB_TOKEN", "publish-fixture")
	t.Setenv("GH_TOKEN", "gh-fixture")
	t.Setenv("GITHUB_TOKEN", "github-fixture")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "model-fixture")
	cmd := exec.Command("/bin/sh", "-c",
		`/bin/sh -c 'test -z "$AO_GITHUB_TOKEN$GH_TOKEN$GITHUB_TOKEN" && test "$GIT_CONFIG_GLOBAL" = /dev/null && test "$GH_CONFIG_DIR" = /dev/null && test "$CLAUDE_CODE_OAUTH_TOKEN" = model-fixture && echo clean'`)
	cmd.Env = envfilter.WithoutSCMCredentials(os.Environ())
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != "clean" {
		t.Fatal("the reviewer child did not receive an isolated environment")
	}
	if os.Getenv("AO_GITHUB_TOKEN") != "publish-fixture" {
		t.Fatal("modified the parent environment")
	}
}

func TestStandaloneReviewPreToolUse(t *testing.T) {
	t.Setenv(envStandaloneReviewRunID, "run-1")
	t.Setenv("AO_REVIEW_WORKER_SESSION_ID", "")
	task := filepath.Join(t.TempDir(), "task.md")
	t.Setenv("AO_REVIEW_TASK_FILE", task)
	const submit = "printf '%s' 'ok' | ao review submit --run run-1 --verdict approved --body -"
	for _, tc := range []struct {
		tool, path, command string
		deny                bool
	}{
		{"Read", task, "", false},
		{"Bash", "", submit, false},
		{"Read", "/home/fixture/.config/gh/hosts.yml", "", true},
		{"Read", "/proc/self/environ", "", true},
		{"Grep", "", "", true},
		{"Bash", "", "gh auth token", true},
		{"Bash", "", "git credential fill", true},
		{"Bash", "", "printf '%s' fixture", true},
		{"Bash", "", submit + " && gh pr merge", true},
		{"Bash", "", strings.Replace(submit, "run-1", "other", 1), true},
	} {
		payload := fmt.Sprintf(`{"tool_name":%q,"tool_input":{"file_path":%q,"command":%q}}`, tc.tool, tc.path, tc.command)
		out, _, err := executeCLI(t, Deps{In: strings.NewReader(payload)}, "hooks", "claude-code", "pre-tool-use")
		if err != nil {
			t.Fatal(err)
		}
		if !tc.deny && out == "" {
			continue
		}
		var res claudePreToolUseDenyOutput
		if !tc.deny || json.Unmarshal([]byte(out), &res) != nil || res.HookSpecificOutput.PermissionDecision != "deny" || res.HookSpecificOutput.HookEventName != "PreToolUse" {
			t.Errorf("unexpected tool decision for %s (deny = %v)", tc.tool, tc.deny)
		}
	}
}

// An ordinary git credential lookup can use the account config or the
// checkout surrounding AO_DATA_DIR even if all token variables are gone.
func TestStandaloneReviewGitCredentialDiscovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell fixture")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_COUNT", "0")
	t.Setenv("GIT_CONFIG_PARAMETERS", "")
	t.Setenv("GIT_TERMINAL_PROMPT", "0")
	t.Setenv("GIT_ASKPASS", "false")
	t.Setenv("GIT_DIR", filepath.Join(dir, ".git"))
	if err := exec.Command("git", "init", "--template=", "-q").Run(); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("git", "config", "--local", "credential.helper", "!f() { echo username=fixture; echo password=synthetic; }; f").Run(); err != nil {
		t.Fatal(err)
	}
	if err := os.Unsetenv("GIT_DIR"); err != nil {
		t.Fatal(err)
	}
	const probe = `printf 'protocol=https\nhost=fixture.invalid\n\n' | git credential fill >/dev/null 2>&1`
	if err := exec.Command("/bin/sh", "-c", probe).Run(); err != nil {
		t.Fatal("fixture credential helper not observable in the control")
	}
	cmd := exec.Command("/bin/sh", "-c", probe+" || echo blocked")
	cmd.Env = envfilter.WithoutSCMCredentials(os.Environ())
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != "blocked" {
		t.Fatal("reviewer discovered local Git credentials")
	}
}

// The explicit project path must never degrade to the ordinary request on an old daemon.
func TestStandaloneReviewExplicitProjectRoute(t *testing.T) {
	const ref = "https://github.com/o/r/pull/42"
	for _, tc := range []struct {
		name      string
		args      []string
		status    int
		wantPath  string
		wantBody  map[string]string
		wantError string
	}{
		{"standalone project", []string{"review", "standalone", ref, "--project", "match"}, http.StatusOK, "/api/v1/reviews/standalone/project", map[string]string{"prUrl": ref, "projectId": "match"}, ""},
		{"pr mode project", []string{"review", "pr", ref, "--mode", "standalone", "--project", "match"}, http.StatusOK, "/api/v1/reviews/standalone/project", map[string]string{"prUrl": ref, "projectId": "match"}, ""},
		{"old daemon refuses new path", []string{"review", "standalone", ref, "--project", "match"}, http.StatusNotFound, "/api/v1/reviews/standalone/project", map[string]string{"prUrl": ref, "projectId": "match"}, "update AO"},
		{"no ambient project", []string{"review", "standalone", ref}, http.StatusOK, "/api/v1/reviews/standalone", map[string]string{"prUrl": ref}, ""},
		{"list with project", []string{"review", "standalone", "--project", "match"}, 0, "", nil, "requires a PR URL"},
		{"empty explicit project", []string{"review", "standalone", ref, "--project="}, 0, "", nil, "explicit, nonempty"},
		{"bot with project", []string{"review", "standalone", ref, "--bot", "review", "--project", "match"}, 0, "", nil, "cannot override an AO Mate command"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := setReviewEnv(t)
			t.Setenv("AO_PROJECT_ID", "ambient-unrelated")
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPost && r.URL.Path == "/internal/telemetry/cli-invoked" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				calls.Add(1)
				if r.Method != http.MethodPost || r.URL.Path != tc.wantPath {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
				}
				var got map[string]string
				if err := json.NewDecoder(r.Body).Decode(&got); err != nil || len(got) != len(tc.wantBody) {
					t.Errorf("invalid request body: %v %v", got, err)
				}
				for key, value := range tc.wantBody {
					if got[key] != value {
						t.Errorf("wrong %s: %q", key, got[key])
					}
				}
				w.Header().Set("Content-Type", "application/json")
				status := tc.status
				if status == 0 {
					status = http.StatusInternalServerError
				}
				w.WriteHeader(status)
				fmt.Fprint(w, `{"jobs":[]}`)
			}))
			defer srv.Close()
			writeRunFileFor(t, cfg, srv)
			_, _, err := executeCLI(t, aliveDeps(), tc.args...)
			if tc.wantError == "" && err != nil || tc.wantError != "" && (err == nil || !strings.Contains(err.Error(), tc.wantError)) {
				t.Fatalf("unexpected result: %v", err)
			}
			wantCalls := int32(0)
			if tc.wantPath != "" {
				wantCalls = 1
			}
			if calls.Load() != wantCalls {
				t.Fatalf("calls=%d, want %d", calls.Load(), wantCalls)
			}
		})
	}
}
