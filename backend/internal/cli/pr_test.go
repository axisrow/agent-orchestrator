package cli

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd"
	prsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/pr"
)

const prMergeTestURL = "https://github.com/acme/widgets/pull/42"
const prMergeTestHeadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const prMergeMovedHeadSHA = "cccccccccccccccccccccccccccccccccccccccc"
const prMergeGitHubPath = "/repos/acme/widgets/pulls/42/merge"

const pr42IdentityBody = `{"number":42,"url":"https://github.com/acme/widgets/pull/42","headSha":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`

type prMergeCapture struct {
	getPath  string
	postPath string
	postBody string
	order    []string
}

// prMergeServer answers GET /prs/42 with identityBody and the merge POST with
// mergeBody, recording both requests in order.
func prMergeServer(t *testing.T, identityBody, mergeBody string) (*httptest.Server, *prMergeCapture) {
	t.Helper()
	capture := &prMergeCapture{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqBody, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/prs/42":
			capture.getPath = r.URL.Path
			capture.order = append(capture.order, "get")
			_, _ = io.WriteString(w, identityBody)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/prs/42/merge":
			capture.postPath = r.URL.Path
			capture.postBody = string(reqBody)
			capture.order = append(capture.order, "post")
			_, _ = io.WriteString(w, mergeBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, capture
}

func TestPRMergeResolvesIdentityBeforeMerging(t *testing.T) {
	cfg := setConfigEnv(t)
	srv, capture := prMergeServer(t, pr42IdentityBody, `{"ok":true,"prNumber":42,"method":"squash"}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "pr", "merge", "#42")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if strings.Join(capture.order, ",") != "get,post" {
		t.Fatalf("request order = %v, want get,post", capture.order)
	}
	if capture.getPath != "/api/v1/prs/42" || capture.postPath != "/api/v1/prs/42/merge" {
		t.Fatalf("paths = %q, %q", capture.getPath, capture.postPath)
	}
	var req struct {
		PRURL           string `json:"prUrl"`
		ExpectedHeadSHA string `json:"expectedHeadSha"`
	}
	if err := json.Unmarshal([]byte(capture.postBody), &req); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if req.PRURL != "https://github.com/acme/widgets/pull/42" || req.ExpectedHeadSHA != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("merge body = %q", capture.postBody)
	}
	if !strings.Contains(out, "merged PR #42 using squash") {
		t.Fatalf("stdout = %q", out)
	}
}

func TestPRMergeSurfacesIdentityError(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"message":"Unknown PR","code":"PR_NOT_FOUND","requestId":"req-9"}`)
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, aliveDeps(), "pr", "merge", "42")
	if got := ExitCode(err); got != 1 {
		t.Fatalf("exit code = %d, want 1; err=%v", got, err)
	}
	for _, want := range []string{"Unknown PR", "PR_NOT_FOUND", "req-9"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want %q", err, want)
		}
	}
}

func TestPRMergeOmitsMissingMethodFromOutput(t *testing.T) {
	cfg := setConfigEnv(t)
	srv, _ := prMergeServer(t, pr42IdentityBody, `{"ok":true,"prNumber":42}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "pr", "merge", "42")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if out != "merged PR #42\n" {
		t.Fatalf("stdout = %q, want %q", out, "merged PR #42\n")
	}
}

func TestPRMergeRejectsInvalidNumber(t *testing.T) {
	setConfigEnv(t)

	for _, number := range []string{"0", "-1", "abc", "#"} {
		t.Run(number, func(t *testing.T) {
			_, _, err := executeCLI(t, aliveDeps(), "pr", "merge", number)
			if got := ExitCode(err); got != 2 {
				t.Fatalf("exit code = %d, want 2; err=%v", got, err)
			}
		})
	}
}

func TestPRMergeRequiresExactlyOneArgument(t *testing.T) {
	setConfigEnv(t)

	for _, args := range [][]string{
		{"pr", "merge"},
		{"pr", "merge", "42", "43"},
	} {
		_, _, err := executeCLI(t, aliveDeps(), args...)
		if got := ExitCode(err); got != 2 {
			t.Fatalf("args = %v, exit code = %d, want 2; err=%v", args, got, err)
		}
	}
}

func TestPRMergeSurfacesDaemonError(t *testing.T) {
	cfg := setConfigEnv(t)
	srv, _ := reviewServer(t, http.StatusConflict, `{"message":"PR is not mergeable","code":"PR_NOT_MERGEABLE","requestId":"req-1"}`)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, aliveDeps(), "pr", "merge", "42")
	if got := ExitCode(err); got != 1 {
		t.Fatalf("exit code = %d, want 1; err=%v", got, err)
	}
	for _, want := range []string{"PR is not mergeable", "PR_NOT_MERGEABLE", "req-1"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("err = %q, want %q", err, want)
		}
	}
}

// gateGitHub stands in for GitHub under the real `ao pr merge` path: it answers
// the reads the daemon makes before a merge and records every merge call. A
// call merges only the head it holds at that moment, as GitHub's sha check does.
type gateGitHub struct {
	t           *testing.T
	mu          sync.Mutex
	merges      []gateMergeCall
	refused     []string
	readStatus  int
	trackedHead string
	head        string
	headAtMerge string
	mergeable   string
	mergeState  string
	decision    any
	initial     string
	draft       bool
	closed      bool
	rollup      map[string]any
	reviews     []any
	partial     bool
}

type gateMergeCall struct {
	SHA    string `json:"sha"`
	Method string `json:"merge_method"`
}

func newGateGitHub(t *testing.T) *gateGitHub {
	g := &gateGitHub{
		t: t, readStatus: http.StatusOK, trackedHead: prMergeTestHeadSHA, head: prMergeTestHeadSHA,
		mergeable: "MERGEABLE", mergeState: "CLEAN", decision: "APPROVED",
		rollup: gateRollup("COMPLETED", "SUCCESS"),
	}
	g.headAtMerge = g.head
	g.reviews = []any{gateReview("APPROVED", g.head)}
	return g
}

func gateRollup(status, conclusion string) map[string]any {
	return map[string]any{"contexts": map[string]any{
		"nodes":    []any{map[string]any{"__typename": "CheckRun", "name": "build", "status": status, "conclusion": conclusion}},
		"pageInfo": map[string]any{"hasNextPage": false},
	}}
}

func gateReview(state, commit string) map[string]any {
	return map[string]any{
		"id": "R_" + state + "_" + commit[:4], "state": state,
		"url":    prMergeTestURL + "#pullrequestreview-1",
		"commit": map[string]any{"oid": commit},
		"author": map[string]any{"login": "reviewer", "__typename": "User"},
	}
}

func (g *gateGitHub) pullRequest() map[string]any {
	decision := g.decision
	if g.initial != "" {
		decision = g.initial
	}
	return map[string]any{
		"id": "PR_42", "number": 42, "url": prMergeTestURL, "state": "OPEN",
		"isDraft": g.draft, "merged": false, "closed": g.closed,
		"mergeable": g.mergeable, "mergeStateStatus": g.mergeState, "reviewDecision": decision,
		"headRefName": "feat/x", "headRefOid": g.head, "baseRefName": "main",
		"author":  map[string]any{"login": "octocat"},
		"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"oid": g.head, "statusCheckRollup": g.rollup}}}},
	}
}

func (g *gateGitHub) reviewPage() map[string]any {
	return map[string]any{"data": map[string]any{
		"repo": map[string]any{"pullRequest": map[string]any{
			"reviewDecision":  g.decision,
			"reviewSummaries": map[string]any{"nodes": g.reviews},
			"reviewThreads": map[string]any{
				"nodes":    []any{},
				"pageInfo": map[string]any{"hasPreviousPage": g.partial, "startCursor": "c1"},
			},
		}},
	}}
}

func (g *gateGitHub) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodPost && r.URL.Path == "/graphql":
		switch {
		case g.readStatus != http.StatusOK:
			w.WriteHeader(g.readStatus)
			_, _ = w.Write([]byte(`{"message":"upstream unavailable"}`))
		case strings.Contains(string(body), "reviewThreads"):
			_ = json.NewEncoder(w).Encode(g.reviewPage())
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"pr0": map[string]any{"pullRequest": g.pullRequest()}}})
		}
	case r.Method == http.MethodPut && r.URL.Path == prMergeGitHubPath:
		var call gateMergeCall
		_ = json.Unmarshal(body, &call)
		g.mu.Lock()
		defer g.mu.Unlock()
		if call.SHA != g.headAtMerge {
			g.refused = append(g.refused, call.SHA)
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]any{"message": "Head SHA does not match the current head"})
			return
		}
		g.merges = append(g.merges, call)
		_ = json.NewEncoder(w).Encode(map[string]any{"sha": "merge-sha", "merged": true})
	default:
		g.t.Errorf("unexpected GitHub request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotImplemented)
	}
}

func (g *gateGitHub) results() (merges []gateMergeCall, refused []string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.merges), slices.Clone(g.refused)
}

// gateStore is the one tracked PR AO holds for the gate test.
type gateStore struct{ pr domain.PullRequest }

func (s gateStore) GetPR(context.Context, string) (domain.PullRequest, bool, error) {
	return s.pr, true, nil
}

func (s gateStore) GetPRByNumber(_ context.Context, number int) (domain.PullRequest, bool, error) {
	return s.pr, s.pr.Number == number, nil
}

func (gateStore) ListPublishedReviewGitHubIDsByPR(context.Context, string) ([]string, error) {
	return nil, nil
}

// This merge fixture deliberately tracks a PR without an owning worker. The
// QA policy must not be inferred for it; missing rows remain missing.
func (gateStore) GetSession(context.Context, domain.SessionID) (domain.SessionRecord, bool, error) {
	return domain.SessionRecord{}, false, nil
}

func (gateStore) GetProject(context.Context, string) (domain.ProjectRecord, bool, error) {
	return domain.ProjectRecord{}, false, nil
}

func (gateStore) ListQARunsBySession(context.Context, domain.SessionID) ([]domain.QARun, error) {
	return nil, nil
}

func (gateStore) ListChecks(context.Context, string) ([]domain.PullRequestCheck, error) {
	return nil, nil
}

func (gateStore) ListPRComments(context.Context, string) ([]domain.PullRequestComment, error) {
	return nil, nil
}

func (gateStore) ListPRReviewThreads(context.Context, string) ([]domain.PullRequestReviewThread, error) {
	return nil, nil
}

func (gateStore) ListPRReviews(context.Context, string) ([]domain.PullRequestReview, error) {
	return nil, nil
}

// mergeThroughGate runs `ao pr merge` through the real daemon route, action
// service and GitHub adapter, with GitHub replaced by g.
func mergeThroughGate(t *testing.T, g *gateGitHub) (string, error) {
	t.Helper()
	hub := httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(hub.Close)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	provider, err := github.NewProvider(github.ProviderOptions{
		Token:      github.StaticTokenSource("tkn-test"),
		HTTPClient: hub.Client(),
		RESTBase:   hub.URL,
		GraphQLURL: hub.URL + "/graphql",
		UserAgent:  "ao-pr-merge-gate-test",
		Logger:     log,
	})
	if err != nil {
		t.Fatal(err)
	}
	tracked := domain.PullRequest{URL: prMergeTestURL, Number: 42, Provider: "github", Host: "github.com", Repo: "acme/widgets", HeadSHA: g.trackedHead}
	svc := prsvc.NewActionService(prsvc.ActionDeps{Store: gateStore{pr: tracked}, Reader: provider, Merger: provider, Logger: log, RetryBackoff: time.Millisecond})
	cfg := setConfigEnv(t)
	daemon := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{PRs: svc}, httpd.ControlDeps{}))
	t.Cleanup(daemon.Close)
	writeRunFileFor(t, cfg, daemon)
	out, _, err := executeCLI(t, aliveDeps(), "pr", "merge", "42")
	return out, err
}

func TestPRMergeCallsGitHubOnlyForAnApprovedCurrentHead(t *testing.T) {
	unmet := "PR_PRECONDITIONS_UNMET"
	for _, tc := range []struct {
		name     string
		setup    func(*gateGitHub)
		wantCode string
		merges   int
		refused  int
	}{
		{name: "approved on the exact head", merges: 1},
		{name: "approval absent, only a comment", wantCode: unmet, setup: func(g *gateGitHub) {
			g.decision = "REVIEW_REQUIRED"
			g.reviews = []any{gateReview("COMMENTED", g.head)}
		}},
		{name: "approval dismissed", wantCode: unmet, setup: func(g *gateGitHub) {
			g.decision = "REVIEW_REQUIRED"
			g.reviews = nil
		}},
		{name: "approval dismissed between PR and review reads", wantCode: unmet, setup: func(g *gateGitHub) {
			g.initial, g.decision = "APPROVED", "REVIEW_REQUIRED"
			g.reviews = nil
		}},
		{name: "approval unverifiable on review recheck", wantCode: unmet, setup: func(g *gateGitHub) {
			g.initial, g.decision = "APPROVED", nil
		}},
		{name: "no review required on either read", merges: 1, setup: func(g *gateGitHub) {
			g.decision = nil
			g.reviews = nil
		}},
		{name: "approval on an earlier head", wantCode: unmet, setup: func(g *gateGitHub) {
			g.reviews = []any{gateReview("APPROVED", prMergeMovedHeadSHA)}
		}},
		{name: "changes requested", wantCode: unmet, setup: func(g *gateGitHub) {
			g.decision = "CHANGES_REQUESTED"
			g.reviews = []any{gateReview("CHANGES_REQUESTED", g.head)}
		}},
		{name: "draft", wantCode: unmet, setup: func(g *gateGitHub) { g.draft = true }},
		{name: "closed on GitHub", wantCode: unmet, setup: func(g *gateGitHub) { g.closed = true }},
		{name: "required CI failing", wantCode: unmet, setup: func(g *gateGitHub) {
			g.rollup = gateRollup("COMPLETED", "FAILURE")
		}},
		{name: "required CI pending", wantCode: unmet, setup: func(g *gateGitHub) {
			g.rollup = gateRollup("IN_PROGRESS", "")
		}},
		{name: "nothing checks the head", merges: 1, setup: func(g *gateGitHub) { g.rollup = nil }},
		{name: "branch protection blocks the merge", wantCode: unmet, setup: func(g *gateGitHub) {
			g.mergeState = "BLOCKED"
		}},
		{name: "GitHub has not computed mergeability", wantCode: unmet, setup: func(g *gateGitHub) {
			g.mergeable = "UNKNOWN"
		}},
		{name: "GitHub unreadable", wantCode: "PR_PROVIDER_UNAVAILABLE", setup: func(g *gateGitHub) {
			g.readStatus = http.StatusBadGateway
		}},
		{name: "review threads read is incomplete", wantCode: unmet, setup: func(g *gateGitHub) {
			g.partial = true
		}},
		{name: "head moved on GitHub before the recheck", wantCode: "PR_HEAD_CHANGED", setup: func(g *gateGitHub) {
			g.head, g.headAtMerge = prMergeMovedHeadSHA, prMergeMovedHeadSHA
		}},
		{name: "head moved between the recheck and the merge", wantCode: "PR_HEAD_CHANGED", refused: 1, setup: func(g *gateGitHub) {
			g.headAtMerge = prMergeMovedHeadSHA
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGateGitHub(t)
			if tc.setup != nil {
				tc.setup(g)
			}
			out, err := mergeThroughGate(t, g)

			merges, refused := g.results()
			if len(merges) != tc.merges || len(refused) != tc.refused {
				t.Fatalf("GitHub merges = %v, refused = %v; want %d and %d", merges, refused, tc.merges, tc.refused)
			}
			wantExit := 1
			if tc.wantCode == "" {
				wantExit = 0
			}
			if got := ExitCode(err); got != wantExit {
				t.Fatalf("exit code = %d, want %d; err=%v", got, wantExit, err)
			}
			if tc.wantCode != "" && !strings.Contains(err.Error(), tc.wantCode) {
				t.Fatalf("err = %q, want %s", err, tc.wantCode)
			}
			if strings.Contains(out, "merged PR") != (tc.merges == 1) {
				t.Fatalf("stdout = %q after %d merge(s)", out, len(merges))
			}
			if tc.merges == 1 && (merges[0].SHA != prMergeTestHeadSHA || merges[0].Method != "squash") {
				t.Fatalf("merge call = %v, want the reviewed head and squash", merges[0])
			}
			if tc.refused == 1 && refused[0] != prMergeTestHeadSHA {
				t.Fatalf("refused merge asked for %s, want the reviewed head", refused[0])
			}
		})
	}
}

func TestPRResolveCommentsPostsIDs(t *testing.T) {
	cfg := setConfigEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"ok":true,"resolved":2}`)
	writeRunFileFor(t, cfg, srv)

	out, errOut, err := executeCLI(t, aliveDeps(), "pr", "resolve-comments", "42", "thread-1", "thread-2")
	if err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if capture.method != http.MethodPost || capture.path != "/api/v1/prs/42/resolve-comments" {
		t.Fatalf("request = %s %s", capture.method, capture.path)
	}
	var req resolveCommentsRequest
	if err := json.Unmarshal([]byte(capture.body), &req); err != nil {
		t.Fatalf("decode body: %v", err)
	}
	if len(req.CommentIDs) != 2 || req.CommentIDs[0] != "thread-1" || req.CommentIDs[1] != "thread-2" {
		t.Fatalf("comment ids = %v", req.CommentIDs)
	}
	if !strings.Contains(out, "resolved 2 review thread(s) on PR #42") {
		t.Fatalf("stdout = %q", out)
	}
}

func TestPRResolveCommentsAllowsNoIDs(t *testing.T) {
	cfg := setConfigEnv(t)
	srv, capture := reviewServer(t, http.StatusOK, `{"ok":true,"resolved":3}`)
	writeRunFileFor(t, cfg, srv)

	if _, errOut, err := executeCLI(t, aliveDeps(), "pr", "resolve-comments", "42"); err != nil {
		t.Fatalf("unexpected error: %v\nstderr=%s", err, errOut)
	}
	if strings.TrimSpace(capture.body) != "{}" {
		t.Fatalf("body = %q, want {}", capture.body)
	}
}

func TestPRResolveCommentsRequiresPRNumber(t *testing.T) {
	setConfigEnv(t)

	_, _, err := executeCLI(t, aliveDeps(), "pr", "resolve-comments")
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2; err=%v", got, err)
	}
}

type passportStore struct{ gateStore }

func (s passportStore) PRPassport(_ context.Context, ref string, n int) (domain.PRPassport, bool, error) {
	if n != 42 || ref != prMergeTestURL {
		return domain.PRPassport{}, false, nil
	}
	return domain.PRPassport{URL: ref, HeadSHA: prMergeTestHeadSHA}, true, nil
}

func TestPRPassport(t *testing.T) {
	cfg := setConfigEnv(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	svc := prsvc.NewActionService(prsvc.ActionDeps{Store: passportStore{}, Logger: log})
	srv := httptest.NewServer(httpd.NewRouterWithControl(config.Config{}, log, nil, httpd.APIDeps{PRs: svc}, httpd.ControlDeps{}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	out, stderr, err := executeCLI(t, aliveDeps(), "pr", "passport", prMergeTestURL)
	if err != nil || !json.Valid([]byte(out)) || !strings.Contains(out, prMergeTestHeadSHA) {
		t.Fatalf("output %s %s %v", out, stderr, err)
	}
	summary, _, err := executeCLI(t, aliveDeps(), "pr", "passport", "--compact", prMergeTestURL)
	repeat, _, retryErr := executeCLI(t, aliveDeps(), "pr", "passport", "--compact", prMergeTestURL)
	if err != nil || retryErr != nil || summary != repeat || !strings.Contains(summary, "reportSha256") || strings.Contains(summary, "github.com") {
		t.Fatalf("compact %s %v %v", summary, err, retryErr)
	}
	for _, args := range [][]string{{"pr", "passport"}, {"pr", "passport", "bad"}, {"pr", "passport", "https://github.com/acme/other/pull/42"}} {
		if _, _, err := executeCLI(t, aliveDeps(), args...); err == nil {
			t.Errorf("accepted %v", args)
		}
	}
}
