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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	reviewsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type syntheticReviewer struct{ calls atomic.Int32 }

func (r *syntheticReviewer) ReviewSnapshot(_ context.Context, _, prompt string, cfg domain.AgentConfig) ([]byte, error) {
	r.calls.Add(1)
	if cfg.Model != "sonnet" || cfg.Effort != "high" || cfg.Permissions != "" || cfg.Env != nil {
		return nil, fmt.Errorf("unsafe reviewer defaults")
	}
	if !strings.Contains(prompt, "+fixed") || !strings.Contains(prompt, strings.Repeat("b", 40)) {
		return nil, fmt.Errorf("missing exact diff")
	}
	if strings.Contains(prompt, strings.Repeat("c", 40)) {
		return []byte(`{"verdict":"changes_requested","body":"Please fix","findings":[{"path":"file.go","line":1,"body":"handle error"}]}`), nil
	}
	return []byte(`{"verdict":"approved","body":"Looks good"}`), nil
}

// Exercise Cobra, the real daemon router, SQLite, the engine and GitHub REST
// adapter together. No session manager, runtime, workplace or real token.
func TestStandaloneReviewCLI(t *testing.T) {
	cfg := setReviewEnv(t)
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
	reviewer := &syntheticReviewer{}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "review-defaults.json"), []byte(`{"harness":"claude-code","agentConfig":{"model":"sonnet","effort":"high","permissions":"accept-edits","env":{"SECRET":"fixture"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := store.ListProjects(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	svc := reviewsvc.New(reviewcore.New(reviewcore.Deps{}), store, reviewsvc.WithReviewPublisher(provider), reviewsvc.WithStandalone(t.Context(), store, provider, reviewer, dir, 1))
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, slog.Default(), nil, httpd.APIDeps{Reviews: svc}, httpd.ControlDeps{}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	call := func(args ...string) []domain.StandaloneReview {
		t.Helper()
		stdout, stderr, err := executeCLI(t, aliveDeps(), append([]string{"review", "standalone", "--json"}, args...)...)
		if err != nil {
			t.Fatalf("%v %s", err, stderr)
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
	id := call(url)[0].Run.ID
	if got := call("https://github.com/O/R/pull/42")[0].Run.ID; got != id {
		t.Fatal("duplicate job")
	}
	approved := wait()[0]
	if approved.Model != "sonnet" || approved.Effort != "high" || approved.Run.Verdict != "approved" || approved.Run.GithubReviewState != "COMMENTED" || approved.Run.SessionID != "" || approved.Routing != "not required" || approved.BaseSHA != base {
		t.Fatalf("bad self review %+v", approved)
	}
	head.Store(strings.Repeat("c", 40))
	if call(url)[0].Run.ID == id {
		t.Fatal("stale job reused")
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
	if after, err := store.ListProjects(t.Context()); err != nil || len(before) != 0 || len(after) != 0 {
		t.Fatal("project registry changed")
	}
	if sessions, err := store.ListAllSessions(t.Context()); err != nil || len(sessions) != 0 || reviewer.calls.Load() != 2 || posts.Load() != 3 {
		t.Fatalf("sessions=%v calls=%d posts=%d err=%v", sessions, reviewer.calls.Load(), posts.Load(), err)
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
