package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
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
}

func (r *standaloneTerminal) AuthStatus(_ context.Context, h domain.ReviewerHarness) (ports.AgentAuthStatus, bool, error) {
	if h != domain.ReviewerClaudeCode {
		return ports.AgentAuthStatusUnauthorized, true, nil
	}
	r.authChecks.Add(1)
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

// Exercise Cobra, the daemon router, SQLite, the native launcher, reviewer
// submit and the GitHub REST adapter without a session manager or live token.
func TestStandaloneReviewCLI(t *testing.T) {
	cfg := setReviewEnv(t)
	home, dir := t.TempDir(), t.TempDir()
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
	const url = "https://github.com/o/r/pull/42"
	var head atomic.Value
	head.Store(strings.Repeat("a", 40))
	base := strings.Repeat("b", 40)
	var posts atomic.Int32
	var published atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/repos/o/r/pulls/42":
			fmt.Fprintf(w, `{"number":42,"state":"open","html_url":%q,"head":{"sha":%q},"base":{"repo":{"full_name":"O/R"},"sha":%q}}`, url, head.Load(), base)
		case r.URL.Path == "/repos/o/r/compare/"+base+"..."+head.Load().(string):
			fmt.Fprint(w, `{"files":[{"filename":"file.go","changes":1,"patch":"@@ -0,0 +1 @@\n+fixed"}]}`)
		case r.URL.Path == "/repos/o/r/pulls/42/files":
			fmt.Fprint(w, `[{"filename":"file.go"}]`)
		case r.URL.Path == "/repos/o/r/pulls/42/reviews" && r.Method == http.MethodPost:
			posts.Add(1)
			var req struct {
				Event, Body string
				Commit      string `json:"commit_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Commit != head.Load() || !strings.Contains(req.Body, "ao-review-run:") {
				t.Errorf("bad review %+v", req)
			}
			switch req.Event {
			case "APPROVE":
				http.Error(w, `{"message":"cannot approve your own pull request"}`, http.StatusUnprocessableEntity)
			case "COMMENT":
				fmt.Fprint(w, `{"id":11,"state":"COMMENTED"}`)
			case "REQUEST_CHANGES":
				published.Store(req.Body)
				http.Error(w, "lost response", http.StatusBadGateway)
			default:
				t.Errorf("unexpected event %s", req.Event)
			}
		case r.URL.Path == "/repos/o/r/pulls/42/reviews" && r.Method == http.MethodGet:
			fmt.Fprintf(w, `[{"id":12,"state":"CHANGES_REQUESTED","body":%q}]`, published.Load())
		default:
			t.Errorf("unexpected provider call %s %s", r.Method, r.URL)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	provider, err := github.NewProvider(github.ProviderOptions{RESTBase: api.URL})
	if err != nil {
		t.Fatal(err)
	}
	store, err := sqlite.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	registry, err := reviewer.NewResolver()
	if err != nil {
		t.Fatal(err)
	}
	terminal := &standaloneTerminal{launched: make(chan ports.RuntimeConfig, 4), destroyed: make(chan string, 8)}
	engine := reviewcore.New(reviewcore.Deps{
		Launcher: reviewcore.NewLauncher(registry, terminal, dir, reviewcore.WithAgentAuth(terminal), reviewcore.WithRunFilePath(cfg.runFile)),
		ProviderEntries: func(context.Context) []agentcreds.GatewayEntry {
			return []agentcreds.GatewayEntry{
				{Scope: agentcreds.GatewayScopeProject, ProjectID: "other", BaseURL: "https://other.invalid"},
				{Scope: agentcreds.GatewayScopeApp, BaseURL: "https://app.invalid"},
			}
		},
	})
	svc := reviewsvc.New(engine, store, reviewsvc.WithReviewPublisher(provider), reviewsvc.WithStandalone(t.Context(), store, provider, dir, 1))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.Default(), nil, httpd.APIDeps{Reviews: svc}, httpd.ControlDeps{}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	call := func(args ...string) []domain.StandaloneReview {
		t.Helper()
		stdout, stderr, err := executeCLI(t, aliveDeps(), append([]string{"review", "standalone", "--json"}, args...)...)
		if err != nil {
			t.Fatalf("%v %s", err, stderr)
		}
		if strings.Contains(stdout, "launchId") || strings.Contains(stdout, "\"attempt\"") {
			t.Fatal("private launch leaked")
		}
		var res struct{ Jobs []domain.StandaloneReview }
		if err := json.Unmarshal([]byte(stdout), &res); err != nil || len(res.Jobs) == 0 {
			t.Fatalf("invalid response %s", stdout)
		}
		return res.Jobs
	}
	wait := func() []domain.StandaloneReview {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			jobs := call()
			if jobs[0].Phase == "complete" {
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
		if env[envStandaloneReviewRunID] != id || env["AO_REVIEW_WORKER_SESSION_ID"] != "" || env["AO_PROJECT_ID"] != "" || env["AO_SESSION_ID"] != "" || env["AO_RUNTIME_LAUNCH_ID"] == "" || env["AO_RUN_FILE"] != cfg.runFile || env["ANTHROPIC_API_KEY"] != "" || env["ANTHROPIC_BASE_URL"] != "https://app.invalid" || env["HOME"] != agentlaunch.RealUserHome() {
			t.Fatal("wrong standalone auth or launch context")
		}
		argv := strings.Join(pane.Argv, " ")
		for _, want := range []string{"agent-process supervise", "--session-id", "Bash(git push:*)", "Bash(gh pr merge:*)", "Edit", "Write", "Bash(ao review submit:*)", "task.md"} {
			if !strings.Contains(argv, want) {
				t.Fatalf("missing %s in %q", want, argv)
			}
		}
		if strings.Contains(argv, "--bare") || strings.Contains(argv, "bypassPermissions") || strings.Contains(argv, "+fixed") {
			t.Fatal("unsafe reviewer launch")
		}
		task, err := os.ReadFile(filepath.Join(pane.WorkspacePath, "prompts", "requests", id, id, "task.md"))
		if err != nil || !strings.Contains(string(task), "+fixed") || !strings.Contains(string(task), base) || !strings.Contains(string(task), head.Load().(string)) || !strings.Contains(string(task), "ao review submit --run "+id) || strings.Contains(string(task), "--session") {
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
	if _, stderr, err := executeCLI(t, aliveDeps(), "review", "pr", url, "--mode", "standalone"); err != nil {
		t.Fatalf("request failed %s %v", stderr, err)
	}
	id := call()[0].Run.ID
	if got := call("https://github.com/O/R/pull/42")[0].Run.ID; got != id {
		t.Fatal("duplicate job")
	}
	first := submit(id, "approved")
	approved := wait()[0]
	if got := <-terminal.destroyed; got != "ptyhost-v1:"+string(first.SessionID) {
		t.Fatalf("removed unrelated pane %q", got)
	}
	if _, err := os.Stat(first.WorkspacePath); !os.IsNotExist(err) {
		t.Fatal("private workspace left behind")
	}
	if approved.Run.Verdict != "approved" || approved.Run.GithubReviewState != "COMMENTED" || approved.Run.SessionID != "" || approved.Routing != "not required" || approved.BaseSHA != base {
		t.Fatalf("bad self review %+v", approved)
	}
	head.Store(strings.Repeat("c", 40))
	second := call(url)[0].Run.ID
	if second == id {
		t.Fatal("stale job reused")
	}
	next := submit(second, "changes_requested", "--comment-path", "file.go", "--comment-line", "1", "--comment-body", "handle error")
	if first.SessionID == next.SessionID || first.WorkspacePath == next.WorkspacePath {
		t.Fatal("reused reviewer")
	}
	jobs := wait()
	if len(jobs) != 2 || jobs[1].Phase != "superseded" || jobs[0].Run.GithubReviewID != "12" || !strings.Contains(jobs[0].Routing, "blocked") {
		t.Fatalf("bad results %+v", jobs)
	}
	call(url)
	stdout, _, err := executeCLI(t, aliveDeps(), "review", "standalone")
	if err != nil || !strings.Contains(stdout, "file.go:1 handle error") || !strings.Contains(stdout, "GitHub COMMENTED") {
		t.Fatalf("bad display %s %v", stdout, err)
	}
	if sessions, err := store.ListAllSessions(t.Context()); err != nil || len(sessions) != 0 || terminal.authChecks.Load() != 2 || posts.Load() != 3 {
		t.Fatalf("sessions=%v calls=%d posts=%d err=%v", sessions, terminal.authChecks.Load(), posts.Load(), err)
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
	for _, tc := range []struct{ command, want string }{
		{command, "allow"},
		{strings.Replace(command, "approved", "changes_requested", 1) + " --comment-path file.go --comment-line 1 --comment-body 'fix'", "allow"},
		{strings.Replace(command, "run-1", "run-2", 1), "deny"},
		{strings.Replace(command, "--run", "--session worker-1 --run", 1), "deny"},
		{command + " && git push", "deny"},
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
