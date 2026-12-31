package github

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ---------------------------------------------------------------------------
// Test scaffolding: programmable httptest.Server with route-based dispatch.
// Tests register handlers per "METHOD path" key; unmatched requests fail
// loudly so an accidental extra call surfaces immediately.
// ---------------------------------------------------------------------------

type recordedReq struct {
	Method string
	Path   string
	Header http.Header
	Body   string
}

type fakeGH struct {
	t        *testing.T
	server   *httptest.Server
	mu       sync.Mutex
	requests []recordedReq
	handlers map[string]http.HandlerFunc
}

func newFakeGH(t *testing.T) *fakeGH {
	t.Helper()
	f := &fakeGH{t: t, handlers: map[string]http.HandlerFunc{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

// on registers a handler for one METHOD + path tuple. Path is taken
// verbatim (no query string).
func (f *fakeGH) on(method, path string, h http.HandlerFunc) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.handlers[method+" "+path] = h
}

func (f *fakeGH) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	hdrCopy := r.Header.Clone()
	f.mu.Lock()
	f.requests = append(f.requests, recordedReq{Method: r.Method, Path: r.URL.Path, Header: hdrCopy, Body: string(body)})
	h, ok := f.handlers[r.Method+" "+r.URL.Path]
	f.mu.Unlock()
	if !ok {
		f.t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		http.Error(w, "no handler", http.StatusNotImplemented)
		return
	}
	r.Body = io.NopCloser(strings.NewReader(string(body)))
	h(w, r)
}

func (f *fakeGH) calls() []recordedReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]recordedReq, len(f.requests))
	copy(out, f.requests)
	return out
}

func (f *fakeGH) callsTo(method, path string) int {
	n := 0
	for _, r := range f.calls() {
		if r.Method == method && r.Path == path {
			n++
		}
	}
	return n
}

// newProviderForTest builds a Provider that talks only to the fake.
func newProviderForTest(t *testing.T, f *fakeGH) *Provider {
	t.Helper()
	p, err := NewProvider(ProviderOptions{
		Token:      StaticTokenSource("tkn-test"),
		HTTPClient: f.server.Client(),
		RESTBase:   f.server.URL,
		GraphQLURL: f.server.URL + "/graphql",
		UserAgent:  "ao-scm-test",
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return p
}

func ctx() context.Context { return context.Background() }

func TestAuthenticatedIdentityCachesHumanUser(t *testing.T) {
	f := newFakeGH(t)
	f.on(http.MethodGet, "/user", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"login": "Alice", "type": "User"})
	})
	p := newProviderForTest(t, f)

	first, err := p.AuthenticatedIdentity(ctx())
	if err != nil {
		t.Fatal(err)
	}
	second, err := p.AuthenticatedIdentity(ctx())
	if err != nil {
		t.Fatal(err)
	}
	if first != (ports.SCMIdentity{Login: "Alice", Human: true}) || second != first {
		t.Fatalf("identities = %#v, %#v", first, second)
	}
	if got := f.callsTo(http.MethodGet, "/user"); got != 1 {
		t.Fatalf("GET /user calls = %d, want 1", got)
	}
}

func TestAuthenticatedIdentityClassifiesBot(t *testing.T) {
	f := newFakeGH(t)
	f.on(http.MethodGet, "/user", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"login": "ao-bot", "type": "Bot"})
	})
	p := newProviderForTest(t, f)

	got, err := p.AuthenticatedIdentity(ctx())
	if err != nil {
		t.Fatal(err)
	}
	if got != (ports.SCMIdentity{Login: "ao-bot", Human: false}) {
		t.Fatalf("identity = %#v", got)
	}
}

// ---------------------------------------------------------------------------
// Fixture builders. Each test composes a REST pull + GraphQL response so
// it can pin the exact shape it cares about without sharing global state
// with other tests.
// ---------------------------------------------------------------------------

type prFixture struct {
	owner, repo string
	number      int
	rest        map[string]any
	graphql     map[string]any
	jobLogs     map[int64]string // job_id -> log body
}

func basePRFixture() *prFixture {
	return &prFixture{
		owner:  "octocat",
		repo:   "hello",
		number: 42,
		rest: map[string]any{
			"number":             42,
			"title":              "Found a bug",
			"state":              "open",
			"draft":              false,
			"merged":             false,
			"merged_at":          nil,
			"html_url":           "https://github.com/octocat/hello/pull/42",
			"head":               map[string]any{"ref": "feat/x", "sha": "deadbeef"},
			"base":               map[string]any{"ref": "main"},
			"mergeable":          true,
			"rebaseable":         true,
			"mergeable_state":    "clean",
			"merge_state_status": "CLEAN",
		},
		graphql: map[string]any{
			"data": map[string]any{
				"repository": map[string]any{
					"pullRequest": map[string]any{
						"number":           42,
						"url":              "https://github.com/octocat/hello/pull/42",
						"state":            "OPEN",
						"isDraft":          false,
						"merged":           false,
						"closed":           false,
						"mergeable":        "MERGEABLE",
						"mergeStateStatus": "CLEAN",
						"reviewDecision":   "APPROVED",
						"author": map[string]any{
							"login":     "octocat",
							"avatarUrl": "https://avatars.githubusercontent.com/u/583231?v=4",
						},
						"headRefOid": "deadbeef",
						"commits": map[string]any{"nodes": []any{
							map[string]any{"commit": map[string]any{
								"oid": "deadbeef",
								"statusCheckRollup": map[string]any{
									"state": "SUCCESS",
									"contexts": map[string]any{
										"nodes": []any{
											map[string]any{
												"__typename": "CheckRun",
												"name":       "build",
												"status":     "COMPLETED",
												"conclusion": "SUCCESS",
												"detailsUrl": "https://github.com/octocat/hello/runs/9001",
												"databaseId": float64(9001),
											},
										},
										"pageInfo": map[string]any{"hasNextPage": false},
									},
								},
							}},
						}},
						"reviewThreads": map[string]any{"nodes": []any{}},
					},
				},
			},
		},
	}
}

// install wires REST + GraphQL handlers onto the fake.
func (f *prFixture) install(t *testing.T, fake *fakeGH) {
	restPath := "/repos/" + f.owner + "/" + f.repo + "/pulls/" + strconv.Itoa(f.number)
	fake.on(http.MethodGet, restPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `W/"v1"`)
		_ = json.NewEncoder(w).Encode(f.rest)
	})
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(f.graphql)
	})
	for jobID, body := range f.jobLogs {
		fake.on(http.MethodGet, "/repos/"+f.owner+"/"+f.repo+"/actions/jobs/"+strconv.FormatInt(jobID, 10)+"/logs", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte(body))
		})
	}
}

// prData mutates the nested GraphQL pullRequest map.
func (f *prFixture) prData(mut func(pr map[string]any)) *prFixture {
	repoData := f.graphql["data"].(map[string]any)["repository"].(map[string]any)
	pr := repoData["pullRequest"].(map[string]any)
	mut(pr)
	return f
}

func (f *prFixture) prURL() string {
	return "https://github.com/" + f.owner + "/" + f.repo + "/pull/" + strconv.Itoa(f.number)
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestParsePRURL(t *testing.T) {
	cases := []struct {
		name       string
		url        string
		wantOwner  string
		wantRepo   string
		wantNumber int
		wantErr    bool
	}{
		{"web url", "https://github.com/o/r/pull/42", "o", "r", 42, false},
		{"api url", "https://api.github.com/repos/o/r/pulls/42", "o", "r", 42, false},
		{"trailing slash", "https://github.com/o/r/pull/42/", "o", "r", 42, false},
		{"empty", "", "", "", 0, true},
		{"not github", "https://example.com/o/r/pull/1", "", "", 0, true},
		{"bad number", "https://github.com/o/r/pull/abc", "", "", 0, true},
		{"zero", "https://github.com/o/r/pull/0", "", "", 0, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			o, r, n, err := parsePRURL(tc.url)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %s/%s#%d", o, r, n)
				}
				if !errors.Is(err, ErrNotFound) {
					t.Fatalf("err = %v, want wraps ErrNotFound", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parse: %v", err)
			}
			if o != tc.wantOwner || r != tc.wantRepo || n != tc.wantNumber {
				t.Fatalf("got %s/%s#%d, want %s/%s#%d", o, r, n, tc.wantOwner, tc.wantRepo, tc.wantNumber)
			}
		})
	}
}

func TestRestListPullToSCMCarriesHeadRepo(t *testing.T) {
	var pull restListPull
	pull.Number = 7
	pull.State = "open"
	pull.Head.Ref = "feat/x"
	pull.Head.SHA = "deadbeef"
	pull.Head.Repo.FullName = "forker/hello"
	pull.Base.Ref = "main"
	pull.User.Login = "octocat"
	pull.User.AvatarURL = "https://avatars.githubusercontent.com/u/583231?v=4"

	obs := restListPullToSCM(pull)
	if obs.SourceBranch != "feat/x" {
		t.Fatalf("SourceBranch = %q, want feat/x", obs.SourceBranch)
	}
	if obs.HeadRepo != "forker/hello" {
		t.Fatalf("HeadRepo = %q, want forker/hello", obs.HeadRepo)
	}
	if obs.Author != "octocat" || obs.AuthorAvatarURL != "https://avatars.githubusercontent.com/u/583231?v=4" {
		t.Fatalf("author = %q avatar = %q", obs.Author, obs.AuthorAvatarURL)
	}
}

func TestObserve_HappyPath(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !obs.Fetched {
		t.Fatalf("Fetched = false; want true")
	}
	if obs.URL != fx.prURL() {
		t.Errorf("URL = %q, want %q", obs.URL, fx.prURL())
	}
	if obs.Number != 42 {
		t.Errorf("Number = %d, want 42", obs.Number)
	}
	if obs.Draft || obs.Merged || obs.Closed {
		t.Errorf("Draft/Merged/Closed = %v/%v/%v, want all false", obs.Draft, obs.Merged, obs.Closed)
	}
	if obs.CI != domain.CIPassing {
		t.Errorf("CI = %q, want passing", obs.CI)
	}
	if obs.Review != domain.ReviewApproved {
		t.Errorf("Review = %q, want approved", obs.Review)
	}
	if obs.Mergeability != domain.MergeMergeable {
		t.Errorf("Mergeability = %q, want mergeable", obs.Mergeability)
	}
	if len(obs.Checks) != 1 {
		t.Fatalf("Checks = %#v; want 1 entry", obs.Checks)
	}
	if obs.Checks[0].Status != domain.PRCheckPassed {
		t.Errorf("Checks[0].Status = %q, want passed", obs.Checks[0].Status)
	}
	if obs.Checks[0].LogTail != "" {
		t.Errorf("Checks[0].LogTail = %q; want empty on success", obs.Checks[0].LogTail)
	}
	if obs.Checks[0].CommitHash != "deadbeef" {
		t.Errorf("Checks[0].CommitHash = %q; want deadbeef", obs.Checks[0].CommitHash)
	}
	if len(obs.Comments) != 0 {
		t.Errorf("Comments = %#v; want empty", obs.Comments)
	}
}

func TestObserve_DraftPR(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.rest["draft"] = true
	fx.prData(func(pr map[string]any) { pr["isDraft"] = true })
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !obs.Draft {
		t.Errorf("Draft = false; want true")
	}
}

func TestObserve_MergedPR(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.rest["state"] = "closed"
	fx.rest["merged"] = true
	fx.rest["merged_at"] = "2026-05-30T12:00:00Z"
	fx.prData(func(pr map[string]any) {
		pr["state"] = "MERGED"
		pr["merged"] = true
		pr["closed"] = true
	})
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !obs.Merged {
		t.Errorf("Merged = false; want true")
	}
	if obs.Closed {
		t.Errorf("Closed = true; want false (merged is mutually exclusive)")
	}
}

func TestObserve_ClosedNotMerged(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.rest["state"] = "closed"
	fx.rest["merged"] = false
	fx.rest["merged_at"] = nil
	fx.prData(func(pr map[string]any) {
		pr["state"] = "CLOSED"
		pr["closed"] = true
	})
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !obs.Closed {
		t.Errorf("Closed = false; want true")
	}
	if obs.Merged {
		t.Errorf("Merged = true; want false")
	}
}

func TestObserve_CIStates(t *testing.T) {
	cases := []struct {
		name     string
		nodes    []any
		wantCI   domain.CIState
		wantHead domain.PRCheckStatus
	}{
		{
			name: "passing",
			nodes: []any{
				map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"},
			},
			wantCI:   domain.CIPassing,
			wantHead: domain.PRCheckPassed,
		},
		{
			name: "failing wins over passing",
			nodes: []any{
				map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"},
				map[string]any{"__typename": "CheckRun", "name": "lint", "status": "COMPLETED", "conclusion": "FAILURE"},
			},
			wantCI: domain.CIFailing,
		},
		{
			name: "pending blocks passing-only",
			nodes: []any{
				map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"},
				map[string]any{"__typename": "CheckRun", "name": "test", "status": "IN_PROGRESS"},
			},
			wantCI: domain.CIPending,
		},
		{
			name: "cancelled with nothing running is unknown",
			nodes: []any{
				map[string]any{"__typename": "CheckRun", "name": "deploy", "status": "COMPLETED", "conclusion": "CANCELLED"},
			},
			wantCI: domain.CIUnknown,
		},
		{
			name: "legacy statuscontext failure",
			nodes: []any{
				map[string]any{"__typename": "StatusContext", "context": "ci/legacy", "state": "FAILURE", "targetUrl": "https://ci"},
			},
			wantCI: domain.CIFailing,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGH(t)
			fx := basePRFixture()
			fx.prData(func(pr map[string]any) {
				commits := pr["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
				commit := commits["commit"].(map[string]any)
				roll := commit["statusCheckRollup"].(map[string]any)
				roll["contexts"].(map[string]any)["nodes"] = tc.nodes
			})
			fx.install(t, f)
			p := newProviderForTest(t, f)
			obs, err := p.Observe(ctx(), fx.prURL())
			if err != nil {
				t.Fatalf("Observe: %v", err)
			}
			if obs.CI != tc.wantCI {
				t.Fatalf("CI = %q, want %q", obs.CI, tc.wantCI)
			}
		})
	}
}

func TestObserve_LogTailOnFailure(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.jobLogs = map[int64]string{
		9001: strings.Repeat("line\n", 30) + strings.Join([]string{
			"01", "02", "03", "04", "05", "06", "07", "08", "09", "10",
			"11", "12", "13", "14", "15", "16", "17", "18", "19", "FAILED-LAST",
		}, "\n"),
	}
	fx.prData(func(pr map[string]any) {
		commits := pr["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
		commit := commits["commit"].(map[string]any)
		roll := commit["statusCheckRollup"].(map[string]any)
		roll["contexts"].(map[string]any)["nodes"] = []any{
			map[string]any{
				"__typename": "CheckRun",
				"name":       "build",
				"status":     "COMPLETED",
				"conclusion": "FAILURE",
				"detailsUrl": "https://github.com/octocat/hello/runs/9001",
				"databaseId": float64(9001),
			},
		}
	})
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if obs.CI != domain.CIFailing {
		t.Fatalf("CI = %q, want failing", obs.CI)
	}
	if len(obs.Checks) != 1 {
		t.Fatalf("Checks = %#v", obs.Checks)
	}
	tail := obs.Checks[0].LogTail
	if tail == "" {
		t.Fatalf("LogTail empty; expected last %d lines", ciFailureLogTailLines)
	}
	lines := strings.Split(tail, "\n")
	if len(lines) > ciFailureLogTailLines {
		t.Fatalf("LogTail has %d lines, want ≤ %d", len(lines), ciFailureLogTailLines)
	}
	if !strings.Contains(tail, "FAILED-LAST") {
		t.Fatalf("LogTail missing the actual tail content: %q", tail)
	}
}

func TestObserve_LogTailFetchFailureIsBestEffort(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.prData(func(pr map[string]any) {
		commits := pr["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
		commit := commits["commit"].(map[string]any)
		roll := commit["statusCheckRollup"].(map[string]any)
		roll["contexts"].(map[string]any)["nodes"] = []any{
			map[string]any{
				"__typename": "CheckRun",
				"name":       "build",
				"status":     "COMPLETED",
				"conclusion": "FAILURE",
				"databaseId": float64(9001),
			},
		}
	})
	fx.install(t, f)
	// Job-log endpoint returns 500 — the observation must still come back
	// Fetched=true with a synthetic LogTail.
	f.on(http.MethodGet, "/repos/octocat/hello/actions/jobs/9001/logs", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"server exploded"}`, http.StatusInternalServerError)
	})
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !obs.Fetched {
		t.Fatalf("Fetched = false; log-fetch failures must not flip the whole observation")
	}
	if got := obs.Checks[0].LogTail; !strings.HasPrefix(got, "<log fetch failed:") {
		t.Fatalf("LogTail = %q; want a synthetic <log fetch failed:...> sentinel", got)
	}
}

func TestObserve_MergeabilityStates(t *testing.T) {
	cases := []struct {
		name       string
		mutateREST func(map[string]any)
		mutateGQL  func(map[string]any)
		want       domain.Mergeability
	}{
		{
			name: "mergeable",
			// base fixture is the happy path
			mutateREST: func(m map[string]any) {},
			mutateGQL:  func(m map[string]any) {},
			want:       domain.MergeMergeable,
		},
		{
			name: "conflicting via merge_state_status=DIRTY",
			mutateREST: func(m map[string]any) {
				m["mergeable_state"] = "dirty"
			},
			mutateGQL: func(m map[string]any) {
				m["mergeable"] = "CONFLICTING"
				m["mergeStateStatus"] = "DIRTY"
			},
			want: domain.MergeConflicting,
		},
		{
			name: "blocked by review",
			mutateREST: func(m map[string]any) {
				m["mergeable_state"] = "blocked"
			},
			mutateGQL: func(m map[string]any) {
				m["mergeStateStatus"] = "BLOCKED"
				m["reviewDecision"] = "CHANGES_REQUESTED"
			},
			want: domain.MergeBlocked,
		},
		{
			name: "unstable via merge_state_status=UNSTABLE",
			mutateREST: func(m map[string]any) {
				m["mergeable_state"] = "unstable"
			},
			mutateGQL: func(m map[string]any) {
				m["mergeStateStatus"] = "UNSTABLE"
			},
			want: domain.MergeUnstable,
		},
		{
			name: "unknown when github hasn't computed yet",
			mutateREST: func(m map[string]any) {
				m["mergeable"] = nil
				m["mergeable_state"] = "unknown"
			},
			mutateGQL: func(m map[string]any) {
				m["mergeable"] = "UNKNOWN"
				m["mergeStateStatus"] = "UNKNOWN"
			},
			want: domain.MergeUnknown,
		},
		{
			// Load-bearing aa-18 contract: CI failing must force
			// MergeBlocked even when GitHub still reports the rollup
			// as CLEAN (mergeStateStatus has not yet flipped to
			// UNSTABLE). Without this guard the LCM would think a
			// failing-CI PR is ready to merge.
			name: "ci failing forces blocked even when mergeStateStatus is CLEAN",
			mutateREST: func(m map[string]any) {
				m["mergeable_state"] = "clean"
			},
			mutateGQL: func(m map[string]any) {
				m["mergeable"] = "MERGEABLE"
				m["mergeStateStatus"] = "CLEAN"
				commits := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
				commit := commits["commit"].(map[string]any)
				roll := commit["statusCheckRollup"].(map[string]any)
				// databaseId=0 so the provider skips the per-job log
				// fetch (this test is about mergeability, not log tail).
				roll["contexts"].(map[string]any)["nodes"] = []any{
					map[string]any{"__typename": "CheckRun", "name": "lint", "status": "COMPLETED", "conclusion": "FAILURE", "databaseId": float64(0)},
				}
			},
			want: domain.MergeBlocked,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGH(t)
			fx := basePRFixture()
			tc.mutateREST(fx.rest)
			fx.prData(tc.mutateGQL)
			fx.install(t, f)
			p := newProviderForTest(t, f)
			obs, err := p.Observe(ctx(), fx.prURL())
			if err != nil {
				t.Fatalf("Observe: %v", err)
			}
			if obs.Mergeability != tc.want {
				t.Fatalf("Mergeability = %q, want %q", obs.Mergeability, tc.want)
			}
		})
	}
}

func TestObserve_ReviewDecisions(t *testing.T) {
	cases := []struct {
		name     string
		decision any
		want     domain.ReviewDecision
	}{
		{"approved", "APPROVED", domain.ReviewApproved},
		{"changes requested", "CHANGES_REQUESTED", domain.ReviewChangesRequest},
		{"review required", "REVIEW_REQUIRED", domain.ReviewRequired},
		{"none / null", nil, domain.ReviewNone},
		{"unrecognized falls to none", "WAT", domain.ReviewNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGH(t)
			fx := basePRFixture()
			fx.prData(func(pr map[string]any) { pr["reviewDecision"] = tc.decision })
			fx.install(t, f)
			p := newProviderForTest(t, f)
			obs, err := p.Observe(ctx(), fx.prURL())
			if err != nil {
				t.Fatalf("Observe: %v", err)
			}
			if obs.Review != tc.want {
				t.Fatalf("Review = %q, want %q", obs.Review, tc.want)
			}
		})
	}
}

func TestObserve_BotAuthorFiltering(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.prData(func(pr map[string]any) {
		pr["reviewThreads"] = map[string]any{"nodes": []any{
			map[string]any{
				"id":         "T1",
				"isResolved": false,
				"comments": map[string]any{"nodes": []any{
					map[string]any{
						"id":                "C1",
						"body":              "real human concern",
						"path":              "foo/bar.go",
						"line":              float64(12),
						"url":               "https://github.com/octocat/hello/pull/42#discussion_r1",
						"pullRequestReview": map[string]any{"databaseId": float64(4_876_751_117)},
						"author":            map[string]any{"login": "alice", "__typename": "User"},
					},
				}},
			},
			// Bot thread — must be filtered out entirely.
			map[string]any{
				"id":         "T2",
				"isResolved": false,
				"comments": map[string]any{"nodes": []any{
					map[string]any{
						"id":     "C2",
						"body":   "dependabot says update",
						"path":   "go.mod",
						"line":   float64(1),
						"author": map[string]any{"login": "dependabot[bot]", "__typename": "Bot"},
					},
				}},
			},
			// Resolved thread — must also be filtered out.
			map[string]any{
				"id":         "T3",
				"isResolved": true,
				"comments": map[string]any{"nodes": []any{
					map[string]any{"id": "C3", "body": "lgtm now", "author": map[string]any{"login": "bob", "__typename": "User"}},
				}},
			},
			// Login like "robothon" — must NOT be treated as a bot (aa-18
			// flagged the strings.Contains(login,"bot") fallback as a
			// false-positive magnet; we use the typed signal only).
			map[string]any{
				"id":         "T4",
				"isResolved": false,
				"comments": map[string]any{"nodes": []any{
					map[string]any{"id": "C4", "body": "actual comment", "path": "a.go", "line": float64(3), "author": map[string]any{"login": "robothon", "__typename": "User"}},
				}},
			},
		}}
	})
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if len(obs.Comments) != 2 {
		t.Fatalf("Comments = %#v; want exactly 2 (alice + robothon)", obs.Comments)
	}
	authors := []string{obs.Comments[0].Author, obs.Comments[1].Author}
	if !contains(authors, "alice") {
		t.Errorf("missing alice's comment: %v", authors)
	}
	if !contains(authors, "robothon") {
		t.Errorf("robothon misclassified as bot: %v", authors)
	}
	for _, c := range obs.Comments {
		if c.Resolved {
			t.Errorf("comment %q marked Resolved=true; observation set is unresolved-only", c.ID)
		}
	}
	if obs.Comments[0].ThreadID != "T1" || obs.Comments[0].ReviewID != "4876751117" || obs.Comments[0].URL != "https://github.com/octocat/hello/pull/42#discussion_r1" {
		t.Fatalf("first comment lost URL/thread metadata: %#v", obs.Comments[0])
	}
}

// TestObserve_AllBotThreadsYieldsNilComments pins that a PR whose review
// threads are 100% bot-authored produces Comments == nil but a fully
// fetched observation. The PR Manager downstream must handle a nil
// Comments slice without panicking, and Fetched=true means lifecycle
// can still apply the rest of the observation.
func TestObserve_AllBotThreadsYieldsNilComments(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.prData(func(pr map[string]any) {
		pr["reviewThreads"] = map[string]any{"nodes": []any{
			map[string]any{
				"id":         "T-bot-only",
				"isResolved": false,
				"comments": map[string]any{"nodes": []any{
					map[string]any{"id": "C1", "body": "auto-merged", "author": map[string]any{"login": "dependabot[bot]", "__typename": "Bot"}},
					map[string]any{"id": "C2", "body": "renovate", "author": map[string]any{"login": "renovate[bot]", "__typename": "Bot"}},
				}},
			},
		}}
	})
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if !obs.Fetched {
		t.Fatalf("Fetched = false; want true even when all comments are bots")
	}
	if len(obs.Comments) != 0 {
		t.Fatalf("Comments = %#v; want empty (all authors are bots)", obs.Comments)
	}
}

func contains(ss []string, x string) bool {
	for _, s := range ss {
		if s == x {
			return true
		}
	}
	return false
}

func TestObserve_ETag304Cached(t *testing.T) {
	// Second call to the REST pull endpoint must send If-None-Match and
	// reuse the cached body, while still completing the rest of the
	// observation (GraphQL is always re-fetched — there's no cache for it).
	f := newFakeGH(t)
	fx := basePRFixture()
	var restHits int
	restPath := "/repos/" + fx.owner + "/" + fx.repo + "/pulls/" + strconv.Itoa(fx.number)
	f.on(http.MethodGet, restPath, func(w http.ResponseWriter, r *http.Request) {
		restHits++
		if r.Header.Get("If-None-Match") == `W/"v1"` {
			w.Header().Set("ETag", `W/"v1"`)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", `W/"v1"`)
		_ = json.NewEncoder(w).Encode(fx.rest)
	})
	f.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(fx.graphql)
	})
	p := newProviderForTest(t, f)

	first, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("first Observe: %v", err)
	}
	second, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("second Observe: %v", err)
	}
	if first.CI != second.CI || first.Mergeability != second.Mergeability {
		t.Fatalf("304 replay diverged: %#v vs %#v", first, second)
	}
	if !second.Fetched {
		t.Fatalf("second Fetched = false despite 304 hit")
	}
	if restHits != 2 {
		t.Fatalf("expected 2 hits to the REST pull endpoint (one fresh, one 304), got %d", restHits)
	}
	// And: the second call must have actually sent If-None-Match.
	var sentConditional bool
	for _, r := range f.calls() {
		if r.Method == http.MethodGet && r.Path == restPath && r.Header.Get("If-None-Match") != "" {
			sentConditional = true
			break
		}
	}
	if !sentConditional {
		t.Fatalf("second call did not send If-None-Match; ETag cache is broken")
	}
}

func TestObserve_PrimaryRateLimit(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	reset := time.Now().Add(2 * time.Minute).Unix()
	f.on(http.MethodGet, "/repos/octocat/hello/pulls/42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-RateLimit-Remaining", "0")
		w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(reset, 10))
		http.Error(w, `{"message":"API rate limit exceeded"}`, http.StatusForbidden)
	})
	// GraphQL would never be reached in this scenario.
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	if obs.Fetched {
		t.Fatalf("Fetched = true on rate-limit error; want false")
	}
	var rle *RateLimitError
	if !errors.As(err, &rle) {
		t.Fatalf("err = %v, want *RateLimitError", err)
	}
	if rle.ResetAt.Unix() != reset {
		t.Fatalf("ResetAt = %d, want %d", rle.ResetAt.Unix(), reset)
	}
}

func TestObserve_SecondaryRateLimit(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	f.on(http.MethodGet, "/repos/octocat/hello/pulls/42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		http.Error(w, `{"message":"You have exceeded a secondary rate limit"}`, http.StatusForbidden)
	})
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	if obs.Fetched {
		t.Fatalf("Fetched = true on rate-limit error")
	}
	var rle *RateLimitError
	if !errors.As(err, &rle) {
		t.Fatalf("err = %v, want *RateLimitError", err)
	}
	if rle.RetryAfter != 30*time.Second {
		t.Fatalf("RetryAfter = %v, want 30s", rle.RetryAfter)
	}
}

func TestObserve_AuthFailedSurfacesAsErrAuthFailed(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	f.on(http.MethodGet, "/repos/octocat/hello/pulls/42", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Bad credentials"}`, http.StatusUnauthorized)
	})
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if !errors.Is(err, ErrAuthFailed) {
		t.Fatalf("err = %v, want ErrAuthFailed", err)
	}
	if obs.Fetched {
		t.Fatalf("Fetched = true on auth-failed; want false")
	}
}

func TestObserve_MalformedJSONIsNotFetched(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	f.on(http.MethodGet, "/repos/octocat/hello/pulls/42", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{not valid json`))
	})
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err == nil {
		t.Fatalf("expected decode error, got nil")
	}
	if obs.Fetched {
		t.Fatalf("Fetched = true on decode failure; want false")
	}
}

func TestObserve_NetworkErrorIsNotFetched(t *testing.T) {
	// Point the provider at a closed server to force a transport error.
	f := newFakeGH(t)
	p, err := NewProvider(ProviderOptions{
		Token:      StaticTokenSource("tkn"),
		HTTPClient: &http.Client{Timeout: 200 * time.Millisecond},
		RESTBase:   "http://127.0.0.1:1", // reserved port; refuses connections
		GraphQLURL: "http://127.0.0.1:1/graphql",
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	obs, observeErr := p.Observe(ctx(), "https://github.com/o/r/pull/1")
	if observeErr == nil {
		t.Fatalf("expected network error, got nil")
	}
	if obs.Fetched {
		t.Fatalf("Fetched = true on network error; want false")
	}
	// Reference f so the test linter doesn't flag it; we don't use the
	// fake here but the helper is the canonical way to scope a test.
	_ = f
}

func TestObserve_TokenInjectedAsBearer(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.install(t, f)
	p := newProviderForTest(t, f)
	if _, err := p.Observe(ctx(), fx.prURL()); err != nil {
		t.Fatalf("Observe: %v", err)
	}
	for _, r := range f.calls() {
		if got := r.Header.Get("Authorization"); got != "Bearer tkn-test" {
			t.Fatalf("Authorization header on %s %s = %q, want Bearer tkn-test", r.Method, r.Path, got)
		}
	}
}

func TestStaticTokenSourceRejectsBlank(t *testing.T) {
	if _, err := StaticTokenSource("").Token(context.Background()); !errors.Is(err, ErrNoToken) {
		t.Fatalf("err = %v, want ErrNoToken", err)
	}
	if _, err := StaticTokenSource("   ").Token(context.Background()); !errors.Is(err, ErrNoToken) {
		t.Fatalf("blank-with-spaces: err = %v, want ErrNoToken", err)
	}
}

func TestGHTokenSourceUsesInjectedHook(t *testing.T) {
	calls := 0
	src := &GHTokenSource{
		GH: func(ctx context.Context) (string, error) {
			calls++
			return "from-gh\n", nil
		},
		TokenTTL: time.Hour,
	}
	tok, err := src.Token(context.Background())
	if err != nil {
		t.Fatalf("Token: %v", err)
	}
	if tok != "from-gh" {
		t.Fatalf("Token = %q, want %q", tok, "from-gh")
	}
	// Second call within TTL must be cached.
	if _, err := src.Token(context.Background()); err != nil {
		t.Fatalf("second Token: %v", err)
	}
	if calls != 1 {
		t.Fatalf("GH called %d times; want 1 (cache miss only)", calls)
	}
	// Invalidate and the next call must re-run.
	src.InvalidateToken()
	if _, err := src.Token(context.Background()); err != nil {
		t.Fatalf("third Token: %v", err)
	}
	if calls != 2 {
		t.Fatalf("after invalidate, GH called %d times; want 2", calls)
	}
}

// TestObserve_CIPaginationDegradesPassingToUnknown pins the safety
// guard for the GraphQL contexts pagination: when GitHub reports
// hasNextPage=true, a visible "all passing" set could be hiding a
// failure on the next page. The provider must degrade Passing /
// Pending / Unknown to CIUnknown so downstream code doesn't treat a
// possibly-broken PR as ready. A FAILING verdict from the visible
// page is still safe (and must NOT degrade).
func TestObserve_CIPaginationDegradesPassingToUnknown(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.prData(func(pr map[string]any) {
		commits := pr["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
		commit := commits["commit"].(map[string]any)
		roll := commit["statusCheckRollup"].(map[string]any)
		ctxs := roll["contexts"].(map[string]any)
		// One visible passing context, but hasNextPage=true so a
		// failure could be hiding in the unseen tail.
		ctxs["nodes"] = []any{
			map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"},
		}
		ctxs["pageInfo"] = map[string]any{"hasNextPage": true}
	})
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if obs.CI != domain.CIUnknown {
		t.Fatalf("CI = %q, want CIUnknown (hasNextPage must degrade passing)", obs.CI)
	}
}

func TestObserve_CIPaginationDoesNotMaskKnownFailure(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.prData(func(pr map[string]any) {
		commits := pr["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
		commit := commits["commit"].(map[string]any)
		roll := commit["statusCheckRollup"].(map[string]any)
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = []any{
			map[string]any{"__typename": "CheckRun", "name": "lint", "status": "COMPLETED", "conclusion": "FAILURE", "databaseId": float64(0)},
		}
		ctxs["pageInfo"] = map[string]any{"hasNextPage": true}
	})
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if obs.CI != domain.CIFailing {
		t.Fatalf("CI = %q, want CIFailing (a known failure on page 1 must NOT degrade)", obs.CI)
	}
}

// TestObserve_StatusContextLegacyHasNoLogTail pins that we do NOT try to
// fetch a job log for a legacy commit-status row (those have no Actions
// job ID, so /actions/jobs/0/logs would 404 if we let the path leak).
func TestObserve_StatusContextLegacyHasNoLogTail(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.prData(func(pr map[string]any) {
		commits := pr["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
		commit := commits["commit"].(map[string]any)
		roll := commit["statusCheckRollup"].(map[string]any)
		roll["contexts"].(map[string]any)["nodes"] = []any{
			map[string]any{"__typename": "StatusContext", "context": "ci/legacy", "state": "FAILURE", "targetUrl": "https://ci"},
		}
	})
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if obs.CI != domain.CIFailing {
		t.Fatalf("CI = %q, want failing", obs.CI)
	}
	if len(obs.Checks) != 1 {
		t.Fatalf("Checks = %#v", obs.Checks)
	}
	if obs.Checks[0].LogTail != "" {
		t.Fatalf("LogTail = %q; want empty (StatusContext has no job log)", obs.Checks[0].LogTail)
	}
	if f.callsTo(http.MethodGet, "/repos/octocat/hello/actions/jobs/0/logs") != 0 {
		t.Fatalf("unexpected attempt to fetch a /actions/jobs/0/logs URL")
	}
}

// TestObserve_AssertsPRObservationShape is a belt-and-braces compile-time
// guard that PRObservation has the fields we depend on. If the port adds
// or renames a field, this test fails to compile rather than failing at
// runtime.
func TestObserve_AssertsPRObservationShape(t *testing.T) {
	var o ports.PRObservation
	o.Fetched = true
	o.URL = ""
	o.Number = 0
	o.Draft = false
	o.Merged = false
	o.Closed = false
	o.CI = domain.CIUnknown
	o.Review = domain.ReviewNone
	o.Mergeability = domain.MergeUnknown
	o.Checks = nil
	o.Comments = nil
	_ = o
}

func TestSCMChecksFromGraphQL_StatusContextUsesState(t *testing.T) {
	pr := map[string]any{
		"commits": map[string]any{"nodes": []any{
			map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{
				"contexts": map[string]any{"nodes": []any{
					map[string]any{"__typename": "StatusContext", "context": "legacy", "state": "FAILURE", "targetUrl": "https://ci/legacy"},
					map[string]any{"__typename": "CheckRun", "name": "actions", "status": "COMPLETED", "conclusion": "SUCCESS", "detailsUrl": "https://ci/actions"},
				}},
			}}},
		}},
	}
	checks := scmChecksFromGraphQL(pr)
	if len(checks) != 2 {
		t.Fatalf("checks = %d, want 2: %+v", len(checks), checks)
	}
	if checks[0].Name != "legacy" || checks[0].Status != string(domain.PRCheckFailed) || checks[0].Conclusion != "failure" {
		t.Fatalf("legacy StatusContext not normalized from state: %+v", checks[0])
	}
	if checks[1].Name != "actions" || checks[1].Status != string(domain.PRCheckPassed) || checks[1].Conclusion != "success" {
		t.Fatalf("CheckRun not normalized from conclusion: %+v", checks[1])
	}
}

func TestSCMThreadFromGraphQLMarksThreadBotOnlyWhenAllCommentsAreBots(t *testing.T) {
	mixed := scmThreadFromGraphQL(map[string]any{
		"id":         "T-mixed",
		"path":       "main.go",
		"line":       float64(12),
		"isResolved": false,
		"comments": map[string]any{"nodes": []any{
			map[string]any{"id": "C-human", "body": "please fix", "author": map[string]any{"login": "alice", "__typename": "User"}},
			map[string]any{"id": "C-bot", "body": "automated note", "author": map[string]any{"login": "review-bot", "__typename": "Bot"}},
		}},
	})
	if mixed.IsBot {
		t.Fatalf("mixed human+bot thread marked as bot: %+v", mixed)
	}
	if len(mixed.Comments) != 2 || mixed.Comments[0].IsBot || !mixed.Comments[1].IsBot {
		t.Fatalf("comment bot flags not preserved on mixed thread: %+v", mixed.Comments)
	}

	allBot := scmThreadFromGraphQL(map[string]any{
		"id":         "T-bot",
		"path":       "main.go",
		"line":       float64(12),
		"isResolved": false,
		"comments": map[string]any{"nodes": []any{
			map[string]any{"id": "C-bot-1", "body": "automated note", "author": map[string]any{"login": "review-bot", "__typename": "Bot"}},
			map[string]any{"id": "C-bot-2", "body": "more automation", "author": map[string]any{"login": "other-bot", "__typename": "Bot"}},
		}},
	})
	if !allBot.IsBot {
		t.Fatalf("all-bot thread not marked as bot: %+v", allBot)
	}
}

// rollupPR builds a minimal GraphQL pull-request payload whose head commit
// carries a statusCheckRollup with the given top-level state and contexts.
func rollupPR(state string, contexts ...map[string]any) map[string]any {
	return map[string]any{
		"commits": map[string]any{"nodes": []any{
			map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{
				"state":    state,
				"contexts": map[string]any{"nodes": append([]any{}, anySlice(contexts...)...)},
			}}},
		}},
	}
}

func anySlice(maps ...map[string]any) []any {
	out := make([]any, len(maps))
	for i, m := range maps {
		out[i] = m
	}
	return out
}

// TestSCMObservationInProgressChecksArePending reproduces issue #227: GitHub's
// rollup "state" stays FAILURE while failed checks re-run (and can lag the
// live check runs), so the aggregate must come from the per-check statuses —
// a run with queued/in_progress checks is running, not failing.
func TestSCMObservationInProgressChecksArePending(t *testing.T) {
	pr := rollupPR("FAILURE",
		map[string]any{"__typename": "CheckRun", "name": "test-a", "status": "QUEUED", "conclusion": ""},
		map[string]any{"__typename": "CheckRun", "name": "test-b", "status": "IN_PROGRESS", "conclusion": ""},
		map[string]any{"__typename": "CheckRun", "name": "lint", "status": "COMPLETED", "conclusion": "SUCCESS"},
	)
	obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}, pr)
	if obs.CI.Summary != string(domain.CIPending) {
		t.Fatalf("observer CI summary = %q, want pending while checks run", obs.CI.Summary)
	}
}

func TestSCMObservationSettledFailureIsFailing(t *testing.T) {
	pr := rollupPR("FAILURE",
		map[string]any{"__typename": "CheckRun", "name": "test-a", "status": "COMPLETED", "conclusion": "FAILURE"},
		map[string]any{"__typename": "CheckRun", "name": "lint", "status": "COMPLETED", "conclusion": "SUCCESS"},
	)
	obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}, pr)
	if obs.CI.Summary != string(domain.CIFailing) {
		t.Fatalf("observer CI summary = %q, want failing once nothing runs", obs.CI.Summary)
	}
}

// TestCISummaryFromGraphQLRunningOutranksSettledFailure pins the same
// precedence on the legacy per-URL Observe path so both classify alike:
// while anything is queued or in progress the verdict is pending.
func TestCISummaryFromGraphQLRunningOutranksSettledFailure(t *testing.T) {
	running := ciSummaryFromGraphQL(rollupPR("FAILURE",
		map[string]any{"__typename": "CheckRun", "name": "test-a", "status": "IN_PROGRESS", "conclusion": ""},
		map[string]any{"__typename": "CheckRun", "name": "test-b", "status": "COMPLETED", "conclusion": "FAILURE"},
	))
	if running != domain.CIPending {
		t.Fatalf("ciSummaryFromGraphQL(running+failed) = %q, want pending", running)
	}

	failed := ciSummaryFromGraphQL(rollupPR("FAILURE",
		map[string]any{"__typename": "CheckRun", "name": "test-a", "status": "COMPLETED", "conclusion": "FAILURE"},
	))
	if failed != domain.CIFailing {
		t.Fatalf("ciSummaryFromGraphQL(failed) = %q, want failing", failed)
	}

	passing := ciSummaryFromGraphQL(rollupPR("SUCCESS",
		map[string]any{"__typename": "CheckRun", "name": "lint", "status": "COMPLETED", "conclusion": "SUCCESS"},
	))
	if passing != domain.CIPassing {
		t.Fatalf("ciSummaryFromGraphQL(passing) = %q, want passing", passing)
	}
}

// TestSCMObservationEmptyRollupIsNoChecks pins issue #170: a commit with no
// check runs and no status contexts is a terminal "no checks" verdict, not a
// loading state. With mergeStateStatus CLEAN the same observation must keep
// mergeability mergeable — a docs-only PR in a repo without CI is mergeable,
// and the card must not wait forever for checks that will never exist.
func TestSCMObservationEmptyRollupIsNoChecks(t *testing.T) {
	pr := rollupPR("")
	pr["mergeable"] = "MERGEABLE"
	pr["mergeStateStatus"] = "CLEAN"
	obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}, pr)
	if obs.CI.Summary != string(domain.CINone) {
		t.Fatalf("observer CI summary = %q, want none for an empty rollup", obs.CI.Summary)
	}
	if obs.Mergeability.State != string(domain.MergeMergeable) {
		t.Fatalf("mergeability = %q, want mergeable with no checks and CLEAN", obs.Mergeability.State)
	}
}

// TestCISummaryFromGraphQLEmptyRollupIsNoChecks pins the same verdict on the
// per-URL Observe path so both classification paths agree: a nil rollup with
// a present commit is "no checks"; an incomplete payload (no commits) stays
// unknown.
func TestCISummaryFromGraphQLEmptyRollupIsNoChecks(t *testing.T) {
	noChecks := ciSummaryFromGraphQL(rollupPR(""))
	if noChecks != domain.CINone {
		t.Fatalf("ciSummaryFromGraphQL(empty rollup) = %q, want none", noChecks)
	}

	nilRollupWithCommit := map[string]any{
		"commits": map[string]any{"nodes": []any{
			map[string]any{"commit": map[string]any{"oid": "abc123"}},
		}},
	}
	if got := ciSummaryFromGraphQL(nilRollupWithCommit); got != domain.CINone {
		t.Fatalf("ciSummaryFromGraphQL(nil rollup with commit) = %q, want none", got)
	}

	incomplete := map[string]any{"commits": map[string]any{"nodes": []any{}}}
	if got := ciSummaryFromGraphQL(incomplete); got != domain.CIUnknown {
		t.Fatalf("ciSummaryFromGraphQL(no commits) = %q, want unknown", got)
	}
}

func TestSCMObservationUsesRollupStateWhenContextsPaginated(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		commits := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
		commit := commits["commit"].(map[string]any)
		roll := commit["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = []any{
			map[string]any{"__typename": "CheckRun", "name": "visible-pass", "status": "COMPLETED", "conclusion": "SUCCESS"},
		}
		ctxs["pageInfo"] = map[string]any{"hasNextPage": true}
	})
	obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}, pr)
	if obs.CI.Summary != string(domain.CIFailing) {
		t.Fatalf("observer CI summary = %q, want failing from aggregate rollup state", obs.CI.Summary)
	}
}

// Issue #230 (BeamCraft#407): GitHub's aggregate statusCheckRollup state can
// stay FAILURE after a cancelled/superseded check is re-run green, while the
// complete per-context list — the same rows GitHub UI renders as "All checks
// have passed" — already carries zero failure-class entries. A complete,
// failure-free context set is ground truth: the verdict must follow it, or
// ci_state=failing contradicts the stored checks and the provider forever,
// and mergeability stays blocked on a ci_failing phantom.
func TestSCMObservationZeroFailureContextsOverrideStaleRollupState(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		roll := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = []any{
			map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"},
			map[string]any{"__typename": "CheckRun", "name": "rerun-green", "status": "COMPLETED", "conclusion": "SUCCESS"},
			map[string]any{"__typename": "CheckRun", "name": "docs", "status": "COMPLETED", "conclusion": "SKIPPED"},
		}
		ctxs["pageInfo"] = map[string]any{"hasNextPage": false}
	})
	obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}, pr)
	if obs.CI.Summary != string(domain.CIPassing) {
		t.Fatalf("CI summary = %q, want passing from complete zero-failure contexts", obs.CI.Summary)
	}
	if obs.Mergeability.State != string(domain.MergeMergeable) {
		t.Fatalf("mergeability = %q, want mergeable — must not stay blocked on stale ci_failing", obs.Mergeability.State)
	}
	for _, b := range obs.Mergeability.Blockers {
		if b == "ci_failing" {
			t.Fatalf("mergeability blockers contain ci_failing with zero failing checks: %+v", obs.Mergeability.Blockers)
		}
	}
}

func actionsCheckRun(workflow, name, conclusion string, id float64) map[string]any {
	n := map[string]any{"__typename": "CheckRun", "name": name, "status": "COMPLETED", "conclusion": conclusion, "databaseId": id}
	return n
}

// workflowTestID derives a stable fake workflow databaseId from the workflow
// name so tests key run identity the way the provider does (id + event).
func workflowTestID(name string) int64 {
	var id int64
	for _, r := range name {
		id = id*31 + int64(r)
	}
	return id
}

// actionsCheckRunAt is actionsCheckRun with complete workflow-run metadata,
// the coordinate dropSupersededWorkflowRuns matches reruns on (upstream
// #13718).
func actionsCheckRunAt(workflow, name, conclusion string, id, runNumber, runAttempt float64) map[string]any {
	return actionsCheckRunWithEvent("push", workflow, name, conclusion, id, runNumber, runAttempt)
}

// actionsCheckRunWithEvent overrides the triggering event: run identity is
// (workflow databaseId, event), so two events of one workflow supersede
// independently.
func actionsCheckRunWithEvent(event, workflow, name, conclusion string, id, runNumber, runAttempt float64) map[string]any {
	n := actionsCheckRun(workflow, name, conclusion, id)
	n["checkSuite"] = map[string]any{
		"workflowRun": map[string]any{
			"event":      event,
			"runNumber":  runNumber,
			"runAttempt": runAttempt,
			"workflow":   map[string]any{"databaseId": workflowTestID(workflow)},
		},
	}
	return n
}

// Upstream #13718: a re-run of the same workflow (a newer runNumber)
// supersedes every job of the older run — including jobs the new run does not
// re-create (a gate retired from the workflow, a path-filtered matrix that
// shrank). The orphaned rows from the superseded run must not pin the verdict.
// Supersession is scoped to one workflow+event identity: another workflow's
// newest failing gate and a metadata-less run stay required (fail closed on
// unknown).
func TestCISummarySupersededWorkflowRunDropsOrphanedJobs(t *testing.T) {
	cases := []struct {
		name       string
		nodes      []map[string]any
		wantCI     domain.CIState
		wantFailed []string
	}{
		{
			name: "newer run drops orphaned cancelled gate job from superseded run",
			nodes: []map[string]any{
				actionsCheckRunAt("CI", "changes", "CANCELLED", 1, 1, 1),
				actionsCheckRunAt("CI", "ci-ok", "CANCELLED", 2, 1, 1),
				actionsCheckRunAt("CI", "changes", "SUCCESS", 20, 2, 1),
				func() map[string]any {
					n := actionsCheckRunAt("CI", "frontend / typecheck", "", 21, 2, 1)
					n["status"] = "QUEUED"
					return n
				}(),
			},
			wantCI: domain.CIPending,
		},
		{
			name: "settled newer run drops the orphaned gate so the PR reads passing",
			nodes: []map[string]any{
				actionsCheckRunAt("CI", "changes", "CANCELLED", 1, 1, 1),
				actionsCheckRunAt("CI", "ci-ok", "CANCELLED", 2, 1, 1),
				actionsCheckRunAt("CI", "changes", "SUCCESS", 20, 2, 1),
				actionsCheckRunAt("CI", "ci-ok", "SUCCESS", 21, 2, 1),
			},
			wantCI: domain.CIPassing,
		},
		{
			name: "an orphaned failure from a superseded run does not fail a green replacement",
			nodes: []map[string]any{
				actionsCheckRunAt("CI", "ci-ok", "FAILURE", 2, 1, 1),
				actionsCheckRunAt("CI", "changes", "SUCCESS", 20, 2, 1),
			},
			wantCI: domain.CIPassing,
		},
		{
			name: "a newer attempt of the same job supersedes the failed attempt",
			nodes: []map[string]any{
				actionsCheckRunAt("Go", "lint", "FAILURE", 1, 1, 1),
				actionsCheckRunAt("Go", "lint", "SUCCESS", 2, 1, 2),
			},
			wantCI: domain.CIPassing,
		},
		{
			name: "a newer run of one workflow does not supersede another workflow",
			nodes: []map[string]any{
				actionsCheckRunAt("Go", "lint", "SUCCESS", 20, 2, 1),
				actionsCheckRunAt("Frontend", "build", "SUCCESS", 1, 1, 1),
			},
			wantCI: domain.CIPassing,
		},
		{
			// MAYA-131: dropping workflow A's superseded rows must not lose
			// workflow B's real, still-newest failing gate — it stays required.
			name: "an independent workflow's failing gate stays required while another workflow is superseded",
			nodes: []map[string]any{
				actionsCheckRunAt("Go", "lint", "FAILURE", 1, 1, 1),
				actionsCheckRunAt("Go", "lint", "SUCCESS", 20, 2, 1),
				actionsCheckRunAt("Frontend", "build", "FAILURE", 2, 1, 1),
			},
			wantCI:     domain.CIFailing,
			wantFailed: []string{"build"},
		},
		{
			// MAYA-131: identity is (workflow databaseId, event). A newer push
			// run must not supersede a failing scheduled gate of the same
			// workflow — if the event left the key, this case would read passing.
			name: "a newer run of one event does not supersede another event of the same workflow",
			nodes: []map[string]any{
				actionsCheckRunWithEvent("push", "CI", "changes", "SUCCESS", 20, 2, 1),
				actionsCheckRunWithEvent("schedule", "CI", "nightly-gate", "FAILURE", 2, 1, 1),
			},
			wantCI:     domain.CIFailing,
			wantFailed: []string{"nightly-gate"},
		},
		{
			// MAYA-131: without workflow metadata the run cannot be matched to
			// its reruns, so it is always kept — a failing such check fails the
			// set rather than silently disappearing behind a green newer run.
			name: "a metadata-less failing check is kept and fails closed",
			nodes: []map[string]any{
				actionsCheckRun("Ghost", "external", "FAILURE", 9),
				actionsCheckRunAt("CI", "changes", "SUCCESS", 20, 2, 1),
			},
			wantCI:     domain.CIFailing,
			wantFailed: []string{"external"},
		},
		{
			name: "a run without workflow metadata is always kept and stays conservative",
			nodes: []map[string]any{
				actionsCheckRun("CI", "ci-ok", "CANCELLED", 2),
				actionsCheckRunAt("CI", "changes", "SUCCESS", 20, 2, 1),
			},
			wantCI: domain.CIUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pr := rollupPR("FAILURE", tc.nodes...)
			if got := ciSummaryFromGraphQL(pr); got != tc.wantCI {
				t.Fatalf("ciSummaryFromGraphQL = %q, want %q", got, tc.wantCI)
			}
			obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}, pr)
			if obs.CI.Summary != string(tc.wantCI) {
				t.Fatalf("observer CI summary = %q, want %q", obs.CI.Summary, tc.wantCI)
			}
			if tc.wantFailed == nil {
				return
			}
			var failed []string
			for _, ch := range obs.CI.FailedChecks {
				failed = append(failed, ch.Name)
			}
			if !slices.Equal(failed, tc.wantFailed) {
				t.Fatalf("failed checks = %v, want %v", failed, tc.wantFailed)
			}
		})
	}
}

// GitHub's rollup state stays FAILURE for cancelled checks, so every case here
// starts from that rollup. PR #7964: runs cancelled by a PR body edit showed
// "CI failing" while their replacements ran.
func TestCISummaryCancelledChecksAreNotFailures(t *testing.T) {
	inProgress := func(workflow, name string, id float64) map[string]any {
		n := actionsCheckRun(workflow, name, "", id)
		n["status"] = "IN_PROGRESS"
		return n
	}
	cases := []struct {
		name       string
		nodes      []any
		wantCI     domain.CIState
		wantFailed []string
	}{
		{
			name:   "replacement of the same check still running",
			nodes:  []any{actionsCheckRun("Go", "lint", "CANCELLED", 1), inProgress("Go", "lint", 2)},
			wantCI: domain.CIPending,
		},
		{
			name:   "another check still running",
			nodes:  []any{actionsCheckRun("Go", "lint", "CANCELLED", 1), inProgress("Frontend", "build", 2)},
			wantCI: domain.CIPending,
		},
		{
			name:   "cancelled by hand with no replacement settles as unknown",
			nodes:  []any{actionsCheckRun("Go", "lint", "CANCELLED", 1)},
			wantCI: domain.CIUnknown,
		},
		{
			name:   "cancelled beside passing checks is not passing",
			nodes:  []any{actionsCheckRun("Go", "lint", "CANCELLED", 1), actionsCheckRun("Go", "build", "SUCCESS", 2)},
			wantCI: domain.CIUnknown,
		},
		{
			name:       "a real failure still wins and lists only itself",
			nodes:      []any{actionsCheckRun("Go", "lint", "CANCELLED", 1), actionsCheckRun("Go", "build", "FAILURE", 2)},
			wantCI:     domain.CIFailing,
			wantFailed: []string{"build"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var pr map[string]any
			basePRFixture().prData(func(m map[string]any) {
				pr = m
				commit := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)
				roll := commit["statusCheckRollup"].(map[string]any)
				roll["state"] = "FAILURE"
				roll["contexts"] = map[string]any{"nodes": tc.nodes, "pageInfo": map[string]any{"hasNextPage": false}}
			})
			if got := ciSummaryFromGraphQL(pr); got != tc.wantCI {
				t.Fatalf("ciSummaryFromGraphQL = %q, want %q", got, tc.wantCI)
			}
			obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}, pr)
			if obs.CI.Summary != string(tc.wantCI) {
				t.Fatalf("observer CI summary = %q, want %q", obs.CI.Summary, tc.wantCI)
			}
			var failed []string
			for _, ch := range obs.CI.FailedChecks {
				failed = append(failed, ch.Name)
			}
			if !slices.Equal(failed, tc.wantFailed) {
				t.Fatalf("failed checks = %v, want %v", failed, tc.wantFailed)
			}
			if tc.wantCI != domain.CIFailing && obs.CI.FailedFingerprint != "" {
				t.Fatalf("failed fingerprint = %q, want empty", obs.CI.FailedFingerprint)
			}
		})
	}
}

// Issue #319: a repo without real CI (only a claude responder workflow)
// shows a single SKIPPED check on PRs. Skipped rows decide nothing, so an
// all-skipped latest-run set must read vacuously green instead of pinning
// ci_state=unknown and holding the readiness card in "Checking" forever.
// Conservativeness stays: an unknown row (completed without a conclusion)
// keeps the set unknown.
func TestCISummaryAllSkippedRollupIsVacuouslyGreen(t *testing.T) {
	unknownRun := actionsCheckRun("Ghost", "no-conclusion", "", 1)
	cases := []struct {
		name       string
		nodes      []map[string]any
		wantCI     domain.CIState
		wantFailed []string
	}{
		{
			name:   "all-skipped rollup is passing",
			nodes:  []map[string]any{actionsCheckRun("claude", "claude", "SKIPPED", 1)},
			wantCI: domain.CIPassing,
		},
		{
			name:   "skipped beside passing is passing",
			nodes:  []map[string]any{actionsCheckRun("claude", "claude", "SKIPPED", 1), actionsCheckRun("Go", "build", "SUCCESS", 2)},
			wantCI: domain.CIPassing,
		},
		{
			name:       "skipped beside failing is failing",
			nodes:      []map[string]any{actionsCheckRun("claude", "claude", "SKIPPED", 1), actionsCheckRun("Go", "build", "FAILURE", 2)},
			wantCI:     domain.CIFailing,
			wantFailed: []string{"build"},
		},
		{
			name:   "unknown-only rollup stays unknown",
			nodes:  []map[string]any{unknownRun},
			wantCI: domain.CIUnknown,
		},
		{
			name:   "skipped beside unknown stays unknown",
			nodes:  []map[string]any{actionsCheckRun("claude", "claude", "SKIPPED", 1), unknownRun},
			wantCI: domain.CIUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pr := rollupPR("PENDING", tc.nodes...)
			if got := ciSummaryFromGraphQL(pr); got != tc.wantCI {
				t.Fatalf("ciSummaryFromGraphQL = %q, want %q", got, tc.wantCI)
			}
			obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}, pr)
			if obs.CI.Summary != string(tc.wantCI) {
				t.Fatalf("observer CI summary = %q, want %q", obs.CI.Summary, tc.wantCI)
			}
			var failed []string
			for _, ch := range obs.CI.FailedChecks {
				failed = append(failed, ch.Name)
			}
			if !slices.Equal(failed, tc.wantFailed) {
				t.Fatalf("failed checks = %v, want %v", failed, tc.wantFailed)
			}
		})
	}
}

// Issue #230 acceptance: once a cancelled (or startup-failed) check re-runs
// green (GitHub updates the conclusion in place) the repeat observation must
// flip to passing with mergeability recomputed — even when the aggregate
// rollup state stays FAILURE. A cancelled current attempt itself is not a
// failure (#8000): beside a passing check it settles as unknown, and the PR
// must not read as ready.
func TestSCMObservationCancelledCheckRerunToSuccessClearsFailing(t *testing.T) {
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}
	fixture := func(conclusion string) map[string]any {
		var pr map[string]any
		basePRFixture().prData(func(m map[string]any) {
			pr = m
			roll := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)["statusCheckRollup"].(map[string]any)
			roll["state"] = "FAILURE"
			ctxs := roll["contexts"].(map[string]any)
			ctxs["nodes"] = []any{
				map[string]any{"__typename": "CheckRun", "name": "ci", "status": "COMPLETED", "conclusion": conclusion},
				map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"},
			}
			ctxs["pageInfo"] = map[string]any{"hasNextPage": false}
		})
		return pr
	}

	// Attempt 1: the check's current attempt is cancelled — unknown, not
	// failing (#8000): it proved nothing and must not read as ci_failing.
	obs := scmObservationFromGraphQL(ref, fixture("CANCELLED"))
	if obs.CI.Summary != string(domain.CIUnknown) {
		t.Fatalf("cancelled current attempt: CI summary = %q, want unknown", obs.CI.Summary)
	}

	// Attempt 2: the check re-runs green; repeat observation must recover.
	obs = scmObservationFromGraphQL(ref, fixture("SUCCESS"))
	if obs.CI.Summary != string(domain.CIPassing) {
		t.Fatalf("rerun green: CI summary = %q, want passing (failing must not survive a zero-failure observation)", obs.CI.Summary)
	}
	if obs.Mergeability.State != string(domain.MergeMergeable) {
		t.Fatalf("rerun green: mergeability = %q, want mergeable", obs.Mergeability.State)
	}
}

// beamCraft407RollupNodes is the shape observed live on BeamCraft#407 head
// 114ae3607 (issue #230, 2026-11-01): re-running a failed workflow creates a
// NEW CheckRun while the superseded red run stays in
// statusCheckRollup.contexts. GitHub's check UI renders only the latest run
// per name ("All checks have passed"), but the aggregate state counts the old
// red runs and stays FAILURE. Real databaseIds from the live response: the
// green rerun always carries the greater id.
func beamCraft407RollupNodes() []any {
	return []any{
		map[string]any{"__typename": "CheckRun", "name": "validate local test report", "status": "COMPLETED", "conclusion": "FAILURE", "databaseId": float64(124895480377)},
		map[string]any{"__typename": "CheckRun", "name": "validate local test report", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(124896398565)},
		map[string]any{"__typename": "CheckRun", "name": "CI verdict", "status": "COMPLETED", "conclusion": "FAILURE", "databaseId": float64(124896079553)},
		map[string]any{"__typename": "CheckRun", "name": "CI verdict", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(124898706376)},
		map[string]any{"__typename": "CheckRun", "name": "wasm32 check", "status": "COMPLETED", "conclusion": "SKIPPED", "databaseId": float64(124896080033)},
		map[string]any{"__typename": "CheckRun", "name": "wasm32 check", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(124896446664)},
		map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(124896000001)},
	}
}

// Issue #230 (live villain, follow-up to PR #231): the complete non-paginated
// context set contains superseded red runs next to their green reruns, and
// the verdict must follow the latest run per check name — the rows GitHub UI
// renders — not every raw context node. The #231 classifier counted the
// superseded FAILURE runs, so ci_state=failing was re-recorded over zero
// failing checks (pr_checks upsert collapses duplicates to the last row) and
// mergeability stayed blocked on the ci_failing phantom.
func TestSCMObservationSupersededRunsDedupToLatestPerName(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		roll := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = beamCraft407RollupNodes()
		ctxs["pageInfo"] = map[string]any{"hasNextPage": false}
	})
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}
	obs := scmObservationFromGraphQL(ref, pr)
	if obs.CI.Summary != string(domain.CIPassing) {
		t.Fatalf("CI summary = %q, want passing: every check's latest run is green; superseded FAILURE runs must not decide the verdict", obs.CI.Summary)
	}
	if len(obs.CI.FailedChecks) != 0 {
		t.Fatalf("FailedChecks = %+v, want empty — superseded runs are not failures", obs.CI.FailedChecks)
	}
	names := map[string]bool{}
	for _, ch := range obs.CI.Checks {
		names[ch.Name] = true
	}
	if len(names) != 4 {
		t.Fatalf("checks = %d distinct names (%v), want 4 — duplicate runs must collapse to the latest per name", len(names), names)
	}
	if obs.Mergeability.State != string(domain.MergeMergeable) {
		t.Fatalf("mergeability = %q, want mergeable — must not stay blocked on superseded runs", obs.Mergeability.State)
	}
}

// rerunCheckRun is one Actions CheckRun rollup context with the startedAt
// field the latest-per-name freshness key reads (issue #397).
func rerunCheckRun(name, conclusion, startedAt string, id float64) map[string]any {
	return map[string]any{
		"__typename": "CheckRun",
		"name":       name,
		"status":     "COMPLETED",
		"conclusion": conclusion,
		"startedAt":  startedAt,
		"databaseId": id,
	}
}

// Issue #397 acceptance (live case: BeamCraft PR 805 head fcba6b0d2,
// 2026-11-28): the failed push-run left red CheckRuns on the head and the
// later dispatch-run went all green, so every check name's freshest run is
// green. GitHub still serves mergeable=MERGEABLE with
// mergeStateStatus=UNSTABLE because its raw rollup counts the superseded
// reds — and the merge-precondition gate refused on that aggregate. The
// verdict must follow the latest run per check name: the head is mergeable.
func TestSCMObservationUnstableHeadOverSupersededRedsMerges(t *testing.T) {
	pr := rollupPR("FAILURE",
		rerunCheckRun("CI verdict", "FAILURE", "2026-11-28T11:24:13Z", 46139718329),
		rerunCheckRun("CI verdict", "SUCCESS", "2026-11-28T11:54:44Z", 46141878606),
		rerunCheckRun("validate local test report", "FAILURE", "2026-11-28T11:24:13Z", 46139718330),
		rerunCheckRun("validate local test report", "SUCCESS", "2026-11-28T11:52:04Z", 46141878607),
		rerunCheckRun("quality (ubuntu-latest)", "SUCCESS", "2026-11-28T11:25:01Z", 46139718331),
	)
	pr["mergeable"] = "MERGEABLE"
	pr["mergeStateStatus"] = "UNSTABLE"
	pr["reviewDecision"] = "APPROVED"
	obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 805}, pr)
	if obs.CI.Summary != string(domain.CIPassing) {
		t.Fatalf("CI summary = %q, want passing: every check name's freshest run is green", obs.CI.Summary)
	}
	if obs.Mergeability.State != string(domain.MergeMergeable) || !obs.Mergeability.Mergeable {
		t.Fatalf("mergeability = %+v, want mergeable: UNSTABLE over superseded reds must not refuse the merge gate", obs.Mergeability)
	}
	for _, b := range obs.Mergeability.Blockers {
		if b == "ci_failing" {
			t.Fatalf("blockers contain ci_failing over an all-green latest set: %+v", obs.Mergeability.Blockers)
		}
	}
}

// The reverse case: the freshest run of a name is red — the superseded GREEN
// run must not clear it, and the head stays unmergeable.
func TestSCMObservationFreshRedRunStillBlocks(t *testing.T) {
	pr := rollupPR("FAILURE",
		rerunCheckRun("CI verdict", "SUCCESS", "2026-11-28T11:24:13Z", 46139718329),
		rerunCheckRun("CI verdict", "FAILURE", "2026-11-28T11:54:44Z", 46141878606),
		rerunCheckRun("quality (ubuntu-latest)", "SUCCESS", "2026-11-28T11:25:01Z", 46139718331),
	)
	pr["mergeable"] = "MERGEABLE"
	pr["mergeStateStatus"] = "UNSTABLE"
	pr["reviewDecision"] = "APPROVED"
	obs := scmObservationFromGraphQL(ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 805}, pr)
	if obs.CI.Summary != string(domain.CIFailing) {
		t.Fatalf("CI summary = %q, want failing: the freshest run of the name is red", obs.CI.Summary)
	}
	if obs.Mergeability.Mergeable || obs.Mergeability.State == string(domain.MergeMergeable) {
		t.Fatalf("mergeability = %+v, want not mergeable over a fresh red run", obs.Mergeability)
	}
}

// The freshness key is started_at, not the run id: a run queued early can
// carry a higher databaseId while starting later, and the younger start must
// win (issue #397). Equal startedAt falls back to the greater id — the rerun
// follows its superseded run in connection order.
func TestSCMLatestRunFreshnessFollowsStartedAt(t *testing.T) {
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}

	olderStartWithHigherID := rollupPR("FAILURE",
		rerunCheckRun("ci", "FAILURE", "2026-11-28T11:00:00Z", 200),
		rerunCheckRun("ci", "SUCCESS", "2026-11-28T11:30:00Z", 100),
	)
	if got := scmObservationFromGraphQL(ref, olderStartWithHigherID).CI.Summary; got != string(domain.CIPassing) {
		t.Fatalf("CI summary = %q, want passing: the later startedAt wins over the higher id", got)
	}

	equalStartFallsBackToID := rollupPR("FAILURE",
		rerunCheckRun("ci", "FAILURE", "2026-11-28T11:30:00Z", 100),
		rerunCheckRun("ci", "SUCCESS", "2026-11-28T11:30:00Z", 101),
	)
	if got := scmObservationFromGraphQL(ref, equalStartFallsBackToID).CI.Summary; got != string(domain.CIPassing) {
		t.Fatalf("CI summary = %q, want passing: equal startedAt falls back to the greater databaseId", got)
	}

	// A queued rerun has no startedAt yet (#397 review): the zero timestamp
	// must not lose to the superseded red run real startedAt, or the red
	// would stay latest and the queued window would read failing instead of
	// pending (#227). The id fallback keeps the queued rerun as the latest.
	queuedRerun := rollupPR("FAILURE",
		rerunCheckRun("ci", "FAILURE", "2026-11-28T11:24:13Z", 100),
		map[string]any{
			"__typename": "CheckRun",
			"name":       "ci",
			"status":     "QUEUED",
			"conclusion": "",
			"databaseId": float64(101),
		},
	)
	if got := scmObservationFromGraphQL(ref, queuedRerun).CI.Summary; got != string(domain.CIPending) {
		t.Fatalf("CI summary = %q, want pending: a queued rerun with no startedAt supersedes the red run by id", got)
	}
}

// Issue #230 acceptance: paginated contexts with a FAILURE aggregate caused
// by a cancelled attend whose rerun is already green on the visible page.
// The rerun (higher databaseId) is the check's current state, so the verdict
// is passing; the aggregate must not resurrect failing from the superseded
// attend.
func TestSCMObservationPaginatedCancelledRerunGreenOverridesFailureAggregate(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		roll := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = []any{
			map[string]any{"__typename": "CheckRun", "name": "ci", "status": "COMPLETED", "conclusion": "CANCELLED", "databaseId": float64(10)},
			map[string]any{"__typename": "CheckRun", "name": "ci", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(11)},
			map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(12)},
		}
		ctxs["pageInfo"] = map[string]any{"hasNextPage": true}
	})
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}
	obs := scmObservationFromGraphQL(ref, pr)
	if obs.CI.Summary != string(domain.CIPassing) {
		t.Fatalf("CI summary = %q, want passing: the FAILURE aggregate is explained by the superseded cancelled attend visible on the page", obs.CI.Summary)
	}
}

// beamCraft415RollupNodes is the shape observed live on BeamCraft#415 head
// 18db6e2d6f80 (issue #230 re-reopened, 2026-11-03): 70 rollup contexts over
// mergeable_state=clean, where cancelled matrix-workflow placeholders carry
// the raw expression template in the name ("quality (${{ matrix.os }})") and
// GitHub's check UI never renders them — 26 success + 3 skipped. A template
// name has no real sibling run under the same name, so the latest-run
// projection kept the cancelled placeholder as the check's current state and
// the verdict read failing over an all-green real set. Real databaseIds; the
// "CI verdict" FAILURE→SUCCESS pair guards that the verdict still follows
// the latest run for a name GitHub does render.
func beamCraft415RollupNodes() []any {
	return []any{
		map[string]any{"__typename": "CheckRun", "name": "quality (${{ matrix.os }})", "status": "COMPLETED", "conclusion": "CANCELLED", "databaseId": float64(125360918785)},
		map[string]any{"__typename": "CheckRun", "name": "quality (ubuntu-latest)", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(125372302319)},
		map[string]any{"__typename": "CheckRun", "name": "quality (windows-latest)", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(125372302447)},
		map[string]any{"__typename": "CheckRun", "name": "test (ubuntu-latest, shard ${{ matrix.shard }}/4)", "status": "COMPLETED", "conclusion": "CANCELLED", "databaseId": float64(125360919067)},
		map[string]any{"__typename": "CheckRun", "name": "test (ubuntu-latest, shard 1/4)", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(125373915666)},
		map[string]any{"__typename": "CheckRun", "name": "test (ubuntu-latest, shard 2/4)", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(125373915727)},
		map[string]any{"__typename": "CheckRun", "name": "test (windows-latest, shard ${{ matrix.shard }}/12)", "status": "COMPLETED", "conclusion": "CANCELLED", "databaseId": float64(125360919492)},
		map[string]any{"__typename": "CheckRun", "name": "test (windows-latest, shard 1/12)", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(125375939268)},
		map[string]any{"__typename": "CheckRun", "name": "cold release (${{ matrix.target }})", "status": "COMPLETED", "conclusion": "CANCELLED", "databaseId": float64(125360918663)},
		map[string]any{"__typename": "CheckRun", "name": "cold release (${{ matrix.target }})", "status": "COMPLETED", "conclusion": "SKIPPED", "databaseId": float64(125372304707)},
		map[string]any{"__typename": "CheckRun", "name": "CI verdict", "status": "COMPLETED", "conclusion": "FAILURE", "databaseId": float64(125360918192)},
		map[string]any{"__typename": "CheckRun", "name": "CI verdict", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(125366668494)},
		map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS", "databaseId": float64(125360758709)},
	}
}

// The template-name drop only covers CheckRuns: StatusContext names are set
// verbatim by the commit-status API caller, so a "(${{ ... }})" commit
// status is a real status and keeps its old semantics (a FAILURE context
// still reads failing — issue #230 re-reopened, review follow-up).
func TestSCMObservationTemplateDropSkipsStatusContexts(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		roll := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = []any{
			map[string]any{"__typename": "StatusContext", "context": "legacy ci (${{ matrix }})", "state": "FAILURE"},
			map[string]any{"__typename": "CheckRun", "name": "build", "status": "COMPLETED", "conclusion": "SUCCESS"},
		}
		ctxs["pageInfo"] = map[string]any{"hasNextPage": false}
	})
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 415}
	obs := scmObservationFromGraphQL(ref, pr)
	if obs.CI.Summary != string(domain.CIFailing) {
		t.Fatalf("CI summary = %q, want failing: a FAILURE StatusContext is caller-set, not a matrix placeholder", obs.CI.Summary)
	}
}

// Issue #230 (re-reopened on BeamCraft#415): cancelled matrix placeholders
// with unrendered `${{ ... }}` names are not check runs — GitHub's check UI
// never shows them — so they must not key a check row, carry the verdict, or
// keep ci_state=failing recorded over an all-green real set.
func TestSCMObservationTemplatePlaceholderRunsAreNotChecks(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		roll := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = beamCraft415RollupNodes()
		ctxs["pageInfo"] = map[string]any{"hasNextPage": false}
	})
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 415}
	obs := scmObservationFromGraphQL(ref, pr)
	if obs.CI.Summary != string(domain.CIPassing) {
		t.Fatalf("CI summary = %q, want passing: every rendered check's latest run is green; cancelled template placeholders must not decide the verdict", obs.CI.Summary)
	}
	if len(obs.CI.FailedChecks) != 0 {
		t.Fatalf("FailedChecks = %+v, want empty — placeholders are not failures", obs.CI.FailedChecks)
	}
	want := map[string]bool{
		"quality (ubuntu-latest)":           true,
		"quality (windows-latest)":          true,
		"test (ubuntu-latest, shard 1/4)":   true,
		"test (ubuntu-latest, shard 2/4)":   true,
		"test (windows-latest, shard 1/12)": true,
		"CI verdict":                        true,
		"build":                             true,
	}
	got := map[string]bool{}
	for _, ch := range obs.CI.Checks {
		if strings.Contains(ch.Name, "${{") {
			t.Fatalf("check %q leaked into the rendered set — template placeholders are not checks", ch.Name)
		}
		got[ch.Name] = true
	}
	for name := range want {
		if !got[name] {
			t.Fatalf("check %q missing from the rendered set (%v)", name, got)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("checks = %v, want exactly the rendered GitHub names %v", got, want)
	}
	if obs.Mergeability.State != string(domain.MergeMergeable) {
		t.Fatalf("mergeability = %q, want mergeable — must not stay blocked on placeholder runs", obs.Mergeability.State)
	}
}

// Same live shape under pagination: the placeholders are not on any page
// GitHub renders, so their cancelled conclusions alone explain the FAILURE
// aggregate and must not resurrect failing from it.
func TestSCMObservationPaginatedTemplatePlaceholdersExplainFailureAggregate(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		roll := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = beamCraft415RollupNodes()
		ctxs["pageInfo"] = map[string]any{"hasNextPage": true}
	})
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 415}
	obs := scmObservationFromGraphQL(ref, pr)
	if obs.CI.Summary != string(domain.CIPassing) {
		t.Fatalf("CI summary = %q, want passing: hidden cancelled placeholders alone explain the FAILURE aggregate", obs.CI.Summary)
	}
}

// Issue #230 acceptance: a cached/empty context view must not resurrect
// failing from the aggregate when the provider itself reports the merge
// state CLEAN — CLEAN means GitHub considers every required check green, so
// a FAILURE aggregate alongside it is the proven-lie pattern. Non-clean
// states (UNSTABLE/BLOCKED) keep the conservative aggregate verdict.
func TestSCMObservationEmptyContextsWithFailureAggregateNotFailingWhenClean(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		roll := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)["commit"].(map[string]any)["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = []any{}
		ctxs["pageInfo"] = map[string]any{"hasNextPage": false}
	})
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}
	obs := scmObservationFromGraphQL(ref, pr)
	if obs.CI.Summary == string(domain.CIFailing) {
		t.Fatalf("CI summary = failing, want not-failing: aggregate FAILURE with a CLEAN provider merge state is the stale-aggregate pattern")
	}
	if obs.Mergeability.State != string(domain.MergeMergeable) {
		t.Fatalf("mergeability = %q, want mergeable", obs.Mergeability.State)
	}

	// Careful branch: a non-clean merge state keeps the aggregate verdict.
	pr["mergeStateStatus"] = "UNSTABLE"
	obs = scmObservationFromGraphQL(ref, pr)
	if obs.CI.Summary != string(domain.CIFailing) {
		t.Fatalf("UNSTABLE provider + FAILURE aggregate: CI summary = %q, want failing (guard only fires on CLEAN)", obs.CI.Summary)
	}
}

// The single Observe path shares the latest-run-per-name classification: a
// complete context set with superseded red runs next to green reruns must
// yield passing, not failing.
func TestObserve_SupersededRerunGreenClearsFailing(t *testing.T) {
	f := newFakeGH(t)
	fx := basePRFixture()
	fx.prData(func(pr map[string]any) {
		commits := pr["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
		commit := commits["commit"].(map[string]any)
		roll := commit["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = beamCraft407RollupNodes()
		ctxs["pageInfo"] = map[string]any{"hasNextPage": false}
	})
	fx.install(t, f)
	p := newProviderForTest(t, f)

	obs, err := p.Observe(ctx(), fx.prURL())
	if err != nil {
		t.Fatalf("Observe: %v", err)
	}
	if obs.CI != domain.CIPassing {
		t.Fatalf("CI = %q, want passing from latest-run-per-name classification", obs.CI)
	}
}

func TestSCMBatchQueryRequestsStablePullRequestID(t *testing.T) {
	query, _ := buildSCMBatchQuery([]ports.SCMPRRef{{
		Repo:   ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello"},
		Number: 42,
	}})
	if !strings.Contains(query, "number id url") {
		t.Fatalf("batch query does not request the stable pull request id:\n%s", query)
	}
}

func TestSCMObservationCarriesStableIDAndRequestedURLAlias(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		m["id"] = "PR_kwDOStable"
		m["url"] = "https://github.com/new-owner/hello/pull/42"
	})
	ref := ports.SCMPRRef{
		Repo:   ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "old-owner", Name: "hello", Repo: "old-owner/hello"},
		Number: 42,
		URL:    "https://github.com/old-owner/hello/pull/42",
	}

	obs := scmObservationFromGraphQL(ref, pr)
	if obs.PR.ProviderID != "PR_kwDOStable" {
		t.Fatalf("ProviderID = %q, want PR_kwDOStable", obs.PR.ProviderID)
	}
	if obs.PR.URLAlias != ref.URL {
		t.Fatalf("URLAlias = %q, want %s", obs.PR.URLAlias, ref.URL)
	}
	if obs.Repo != "new-owner/hello" {
		t.Fatalf("Repo = %q, want canonical new-owner/hello", obs.Repo)
	}
	if obs.PR.Author != "octocat" || obs.PR.AuthorAvatarURL != "https://avatars.githubusercontent.com/u/583231?v=4" {
		t.Fatalf("author = %q avatar = %q", obs.PR.Author, obs.PR.AuthorAvatarURL)
	}
}

// A merged PR has no mergeability: GitHub keeps serving its cached
// mergeable/mergeStateStatus after the merge, so the batch observation must
// never report a conflict (or any verdict) for one.
func TestSCMObservationMergedPRIsNeverConflicting(t *testing.T) {
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		m["merged"] = true
		m["state"] = "MERGED"
		m["mergeable"] = "CONFLICTING"
		m["mergeStateStatus"] = "DIRTY"
	})
	ref := ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello"}, Number: 42}

	obs := scmObservationFromGraphQL(ref, pr)
	if obs.Mergeability.State != string(domain.MergeUnknown) || obs.Mergeability.Conflict {
		t.Fatalf("merged PR mergeability = %+v, want unknown without conflict", obs.Mergeability)
	}
}

func TestMergeabilityFromGraphQLMergedPRIsUnknown(t *testing.T) {
	if got := mergeabilityFromGraphQL(map[string]any{"merged": true, "mergeable": "CONFLICTING", "mergeStateStatus": "DIRTY"}, restPull{Merged: true}, domain.CIPassing, domain.ReviewApproved); got != domain.MergeUnknown {
		t.Fatalf("merged PR mergeability = %q, want unknown", got)
	}
	if got := mergeabilityFromGraphQL(map[string]any{"merged": true}, restPull{}, domain.CIPassing, domain.ReviewApproved); got != domain.MergeUnknown {
		t.Fatalf("GraphQL-merged PR mergeability = %q, want unknown", got)
	}
}

func TestSCMMergeabilityBlocksReviewRequiredAndDraft(t *testing.T) {
	cases := []struct {
		name        string
		review      string
		draft       bool
		wantBlocker string
	}{
		{name: "review required", review: string(domain.ReviewRequired), wantBlocker: "review_required"},
		{name: "draft", review: string(domain.ReviewApproved), draft: true, wantBlocker: "draft"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeabilityObservation("MERGEABLE", "CLEAN", string(domain.CIPassing), tc.review, tc.draft, false)
			if got.State != string(domain.MergeBlocked) || got.Mergeable {
				t.Fatalf("mergeability = %+v, want blocked and not mergeable", got)
			}
			if !contains(got.Blockers, tc.wantBlocker) {
				t.Fatalf("blockers = %v, want %q", got.Blockers, tc.wantBlocker)
			}
		})
	}
}

func TestFetchPullRequestsMarksMissingPRNotFound(t *testing.T) {
	fake := newFakeGH(t)
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) { pr = m })
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"pr0": map[string]any{"pullRequest": nil},
				"pr1": map[string]any{"pullRequest": pr},
			},
		})
	})
	p := newProviderForTest(t, fake)
	repo := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}

	obs, err := p.FetchPullRequests(ctx(), []ports.SCMPRRef{
		{Repo: repo, Number: 404},
		{Repo: repo, Number: 42},
	})
	if err != nil {
		t.Fatalf("FetchPullRequests: %v", err)
	}
	if len(obs) != 2 {
		t.Fatalf("observations = %d, want 2", len(obs))
	}
	if obs[0].Fetched || !errors.Is(obs[0].Error, ports.ErrSCMNotFound) {
		t.Fatalf("missing observation = %+v, want Fetched=false ErrSCMNotFound", obs[0])
	}
	if !obs[1].Fetched || obs[1].PR.Number != 42 {
		t.Fatalf("second observation = %+v, want fetched PR 42", obs[1])
	}
}

func TestFetchPullRequestsKeepsBatchWhenOneAliasNotFound(t *testing.T) {
	fake := newFakeGH(t)
	var pr map[string]any
	basePRFixture().prData(func(m map[string]any) { pr = m })
	repo := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}
	const missing = 12
	refs := make([]ports.SCMPRRef, 25)
	data := map[string]any{}
	for i := range refs {
		refs[i] = ports.SCMPRRef{Repo: repo, Number: 100 + i}
		alias := fmt.Sprintf("pr%d", i)
		if i == missing {
			refs[i].Number = 99999999
			data[alias] = map[string]any{"pullRequest": nil}
			continue
		}
		healthy := maps.Clone(pr)
		healthy["number"] = 100 + i
		data[alias] = map[string]any{"pullRequest": healthy}
	}
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": data,
			"errors": []any{map[string]any{
				"type":    "NOT_FOUND",
				"path":    []any{fmt.Sprintf("pr%d", missing), "pullRequest"},
				"message": "Could not resolve to a PullRequest with the number of 99999999.",
			}},
		})
	})
	p := newProviderForTest(t, fake)

	obs, err := p.FetchPullRequests(ctx(), refs)
	if err != nil {
		t.Fatalf("FetchPullRequests: %v", err)
	}
	if got := fake.callsTo(http.MethodPost, "/graphql"); got != 1 {
		t.Fatalf("graphql calls = %d, want 1", got)
	}
	if len(obs) != len(refs) {
		t.Fatalf("observations = %d, want %d", len(obs), len(refs))
	}
	for i, o := range obs {
		if i == missing {
			if o.Fetched || !errors.Is(o.Error, ports.ErrSCMNotFound) || o.PR.Number != 99999999 {
				t.Fatalf("missing observation = %+v, want Fetched=false ErrSCMNotFound for #99999999", o)
			}
			continue
		}
		if !o.Fetched || o.Error != nil || o.PR.Number != 100+i {
			t.Fatalf("observation %d = %+v, want fetched PR %d", i, o, 100+i)
		}
	}
}

func TestFetchPullRequestsKeepsBatchWhenOneRepositoryNotFound(t *testing.T) {
	fake := newFakeGH(t)
	var pr map[string]any
	basePRFixture().prData(func(m map[string]any) { pr = m })
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"pr0": map[string]any{"pullRequest": pr}, "pr1": nil},
			"errors": []any{map[string]any{
				"type":    "NOT_FOUND",
				"path":    []any{"pr1"},
				"message": "Could not resolve to a Repository with the name 'octocat/gone'.",
			}},
		})
	})
	p := newProviderForTest(t, fake)
	repo := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}
	gone := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "gone", Repo: "octocat/gone"}

	obs, err := p.FetchPullRequests(ctx(), []ports.SCMPRRef{{Repo: repo, Number: 42}, {Repo: gone, Number: 7}})
	if err != nil {
		t.Fatalf("FetchPullRequests: %v", err)
	}
	if !obs[0].Fetched || obs[0].PR.Number != 42 {
		t.Fatalf("first observation = %+v, want fetched PR 42", obs[0])
	}
	if obs[1].Fetched || !errors.Is(obs[1].Error, ports.ErrSCMNotFound) {
		t.Fatalf("missing observation = %+v, want Fetched=false ErrSCMNotFound", obs[1])
	}
}

func TestFetchPullRequestsFailsOnOtherGraphQLErrors(t *testing.T) {
	notFound := map[string]any{"type": "NOT_FOUND", "path": []any{"pr1", "pullRequest"}, "message": "Could not resolve to a PullRequest with the number of 404."}
	cases := []struct {
		name   string
		errors []any
		noData bool
	}{
		{name: "forbidden", errors: []any{map[string]any{"type": "FORBIDDEN", "path": []any{"pr1"}, "message": "Resource not accessible by integration"}}},
		{name: "internal", errors: []any{map[string]any{"type": "INTERNAL", "path": []any{"pr1"}, "message": "Something went wrong"}}},
		{name: "not found then forbidden", errors: []any{notFound, map[string]any{"type": "FORBIDDEN", "path": []any{"pr0"}, "message": "Resource not accessible by integration"}}},
		{name: "not found without path", errors: []any{map[string]any{"type": "NOT_FOUND", "message": "Could not resolve to a node."}}},
		{name: "not found with numeric path", errors: []any{map[string]any{"type": "NOT_FOUND", "path": []any{float64(0)}, "message": "Could not resolve to a node."}}},
		{name: "not found without type", errors: []any{map[string]any{"path": []any{"pr1"}, "message": "Could not resolve to a PullRequest."}}},
		{name: "not found inside a pull request", errors: []any{map[string]any{"type": "NOT_FOUND", "path": []any{"pr0", "pullRequest", "mergeQueueEntry"}, "message": "Could not resolve to a MergeQueueEntry."}}},
		{name: "not found outside the batch", errors: []any{map[string]any{"type": "NOT_FOUND", "path": []any{"viewer"}, "message": "Could not resolve to a User."}}},
		{name: "not found without data", errors: []any{notFound}, noData: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeGH(t)
			var pr map[string]any
			basePRFixture().prData(func(m map[string]any) { pr = m })
			body := map[string]any{"errors": tc.errors}
			if !tc.noData {
				body["data"] = map[string]any{
					"pr0": map[string]any{"pullRequest": pr},
					"pr1": map[string]any{"pullRequest": nil},
				}
			}
			fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(body)
			})
			p := newProviderForTest(t, fake)
			repo := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}

			obs, err := p.FetchPullRequests(ctx(), []ports.SCMPRRef{{Repo: repo, Number: 42}, {Repo: repo, Number: 404}})
			if err == nil || obs != nil {
				t.Fatalf("FetchPullRequests = %+v, %v; want nil observations and an error", obs, err)
			}
		})
	}
}

func TestFetchPullRequestsDoesNotFallbackWhenContextPageComplete(t *testing.T) {
	fake := newFakeGH(t)
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) { pr = m })
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "contexts(first:100)") {
			t.Fatalf("batch query should request 100 contexts, body=%s", body)
		}
		if !strings.Contains(string(body), "pageInfo{ hasNextPage endCursor }") {
			t.Fatalf("batch query should request endCursor for fallback, body=%s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"pr0": map[string]any{"pullRequest": pr}},
		})
	})
	p := newProviderForTest(t, fake)
	obs, err := p.FetchPullRequests(ctx(), []ports.SCMPRRef{{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}})
	if err != nil {
		t.Fatalf("FetchPullRequests: %v", err)
	}
	if got := fake.callsTo(http.MethodPost, "/graphql"); got != 1 {
		t.Fatalf("graphql calls = %d, want no fallback", got)
	}
	if len(obs) != 1 || len(obs[0].CI.Checks) != 1 || obs[0].CI.Summary != string(domain.CIPassing) {
		t.Fatalf("observation = %#v", obs)
	}
}

func TestFetchPullRequestsFetchesRemainingCheckContexts(t *testing.T) {
	fake := newFakeGH(t)
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) {
		pr = m
		commits := m["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
		commit := commits["commit"].(map[string]any)
		roll := commit["statusCheckRollup"].(map[string]any)
		roll["state"] = "FAILURE"
		ctxs := roll["contexts"].(map[string]any)
		ctxs["nodes"] = []any{
			map[string]any{"__typename": "CheckRun", "name": "visible-pass", "status": "COMPLETED", "conclusion": "SUCCESS"},
		}
		ctxs["pageInfo"] = map[string]any{"hasNextPage": true, "endCursor": "cursor-1"}
	})
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		call := fake.callsTo(http.MethodPost, "/graphql")
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch call {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"pr0": map[string]any{"pullRequest": pr}},
			})
		case 2:
			if !strings.Contains(string(body), `after:\"cursor-1\"`) && !strings.Contains(string(body), `after:"cursor-1"`) {
				t.Fatalf("fallback query missing cursor, body=%s", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"repo": map[string]any{"pullRequest": map[string]any{
					"commits": map[string]any{"nodes": []any{map[string]any{"commit": map[string]any{"statusCheckRollup": map[string]any{
						"contexts": map[string]any{
							"nodes": []any{
								map[string]any{"__typename": "CheckRun", "name": "hidden-fail", "status": "COMPLETED", "conclusion": "FAILURE"},
							},
							"pageInfo": map[string]any{"hasNextPage": false, "endCursor": nil},
						},
					}}}}},
				}}},
			})
		default:
			t.Fatalf("unexpected graphql call %d", call)
		}
	})
	p := newProviderForTest(t, fake)
	obs, err := p.FetchPullRequests(ctx(), []ports.SCMPRRef{{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}, Number: 42}})
	if err != nil {
		t.Fatalf("FetchPullRequests: %v", err)
	}
	if got := fake.callsTo(http.MethodPost, "/graphql"); got != 2 {
		t.Fatalf("graphql calls = %d, want batch + fallback", got)
	}
	if len(obs) != 1 {
		t.Fatalf("observations = %#v", obs)
	}
	if obs[0].CI.Summary != string(domain.CIFailing) {
		t.Fatalf("CI summary = %q, want aggregate failing", obs[0].CI.Summary)
	}
	if len(obs[0].CI.Checks) != 2 || len(obs[0].CI.FailedChecks) != 1 || obs[0].CI.FailedChecks[0].Name != "hidden-fail" {
		t.Fatalf("checks not completed from fallback: %#v failed=%#v", obs[0].CI.Checks, obs[0].CI.FailedChecks)
	}
}

// Issue #199: a PR whose check-context pagination fails must degrade to a
// per-ref Fetched=false observation instead of failing the whole batch, so
// other PRs sharing the batch keep refreshing and the failing PR keeps its
// retry pressure instead of freezing its stale check snapshot forever.
func TestFetchPullRequestsDegradesCheckContextFallbackFailurePerRef(t *testing.T) {
	fake := newFakeGH(t)
	good := basePRFixture()
	bad := basePRFixture()
	bad.owner, bad.number = "octocat", 43
	bad.prData(func(pr map[string]any) {
		pr["number"] = 43
		pr["url"] = "https://github.com/octocat/hello/pull/43"
		commits := pr["commits"].(map[string]any)["nodes"].([]any)[0].(map[string]any)
		commit := commits["commit"].(map[string]any)
		ctxs := commit["statusCheckRollup"].(map[string]any)["contexts"].(map[string]any)
		ctxs["pageInfo"] = map[string]any{"hasNextPage": true, "endCursor": "cursor-1"}
	})
	good.install(t, fake)
	bad.install(t, fake)
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		call := fake.callsTo(http.MethodPost, "/graphql")
		w.Header().Set("Content-Type", "application/json")
		if call == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"pr0": map[string]any{"pullRequest": batchPRData(good)},
					"pr1": map[string]any{"pullRequest": batchPRData(bad)},
				},
			})
			return
		}
		// Fallback page for the paginated PR: provider explodes.
		http.Error(w, `{"message":"graphql down"}`, http.StatusInternalServerError)
	})
	p := newProviderForTest(t, fake)
	repo := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}
	obs, err := p.FetchPullRequests(ctx(), []ports.SCMPRRef{{Repo: repo, Number: 42}, {Repo: repo, Number: 43}})
	if err != nil {
		t.Fatalf("FetchPullRequests: %v, want per-ref degradation, not a batch failure", err)
	}
	if len(obs) != 2 {
		t.Fatalf("observations = %#v", obs)
	}
	if !obs[0].Fetched || obs[0].PR.Number != 42 || obs[0].CI.Summary != string(domain.CIPassing) {
		t.Fatalf("healthy PR must still refresh: fetched=%v number=%d ci=%q", obs[0].Fetched, obs[0].PR.Number, obs[0].CI.Summary)
	}
	if obs[1].Fetched || obs[1].PR.Number != 43 || obs[1].Error == nil {
		t.Fatalf("paginated PR must degrade to Fetched=false with Error: fetched=%v err=%v", obs[1].Fetched, obs[1].Error)
	}
}

// batchPRData extracts the pullRequest payload a batch response needs.
func batchPRData(fx *prFixture) map[string]any {
	return fx.graphql["data"].(map[string]any)["repository"].(map[string]any)["pullRequest"].(map[string]any)
}

func TestFetchReviewThreadsUsesLatestWindowWithoutFallbackWhenOldestResolved(t *testing.T) {
	fake := newFakeGH(t)
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "reviewThreads(last:50, before:null)") || !strings.Contains(string(body), "isOutdated") {
			t.Fatalf("review query should fetch latest 50, body=%s", body)
		}
		if !strings.Contains(string(body), "reviews(last:20, states:[APPROVED,CHANGES_REQUESTED,COMMENTED])") {
			t.Fatalf("review query should fetch decisive and commented review summaries, body=%s", body)
		}
		if !strings.Contains(string(body), "submittedAt body commit") {
			t.Fatalf("review query should request the review body and commit, body=%s", body)
		}
		if !strings.Contains(string(body), "comments(first:5)") {
			t.Fatalf("review query should cap comments per thread, body=%s", body)
		}
		if !strings.Contains(string(body), "pullRequestReview{ databaseId }") {
			t.Fatalf("review query should request each comment's parent review id, body=%s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"repo": map[string]any{"pullRequest": map[string]any{
				"reviewDecision": "CHANGES_REQUESTED",
				"reviewSummaries": map[string]any{"nodes": []any{
					map[string]any{
						"id":          "review-1",
						"state":       "CHANGES_REQUESTED",
						"url":         "https://github.com/o/r/pull/1#pullrequestreview-1",
						"submittedAt": "2026-06-15T00:00:00Z",
						"body":        "please address the failing test",
						"commit":      map[string]any{"oid": "head-sha-1"},
						"author":      map[string]any{"login": "alice", "__typename": "User"},
					},
					map[string]any{
						"id":          "review-2",
						"state":       "COMMENTED",
						"url":         "https://github.com/o/r/pull/1#pullrequestreview-2",
						"submittedAt": "2026-06-16T00:00:00Z",
						"body":        "non-blocking cleanup suggestion",
						"commit":      map[string]any{"oid": "head-sha-1"},
						"author":      map[string]any{"login": "bob", "__typename": "User"},
					},
				}},
				"reviewThreads": map[string]any{
					"nodes": []any{map[string]any{"id": "latest-resolved", "isOutdated": true, "path": "main.go", "line": 1, "isResolved": true, "comments": map[string]any{"nodes": []any{map[string]any{
						"id": "comment-1", "body": "fix", "url": "https://github.com/o/r/pull/1#discussion_r1", "pullRequestReview": map[string]any{"databaseId": float64(4_876_751_117)}, "author": map[string]any{"login": "alice", "__typename": "User"},
					}}}}},
					"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "latest-start"},
				},
			}}},
		})
	})
	p := newProviderForTest(t, fake)
	review, err := p.FetchReviewThreads(ctx(), ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "r", Repo: "o/r"}, Number: 1})
	if err != nil {
		t.Fatalf("FetchReviewThreads: %v", err)
	}
	if got := fake.callsTo(http.MethodPost, "/graphql"); got != 1 {
		t.Fatalf("graphql calls = %d, want no fallback when oldest latest thread is resolved", got)
	}
	if !review.Partial {
		t.Fatalf("review Partial = false, want true because older pages exist")
	}
	if len(review.Threads) != 1 || review.Threads[0].ID != "latest-resolved" || !review.Threads[0].Outdated {
		t.Fatalf("threads = %#v", review.Threads)
	}
	if len(review.Reviews) != 2 || review.Reviews[0].Author != "alice" || review.Reviews[0].URL != "https://github.com/o/r/pull/1#pullrequestreview-1" || review.Reviews[0].Body != "please address the failing test" || review.Reviews[0].TargetSHA != "head-sha-1" {
		t.Fatalf("reviews = %#v", review.Reviews)
	}
	if review.Reviews[1].Author != "bob" || review.Reviews[1].State != string(domain.ReviewNone) || review.Reviews[1].Body != "non-blocking cleanup suggestion" {
		t.Fatalf("commented review = %#v", review.Reviews[1])
	}
	if len(review.Threads[0].Comments) != 1 || review.Threads[0].Comments[0].ReviewID != "4876751117" || review.Threads[0].Comments[0].URL != "https://github.com/o/r/pull/1#discussion_r1" {
		t.Fatalf("thread comments = %#v", review.Threads[0].Comments)
	}
}

func TestFetchReviewThreadsFetchesOneOlderPageWhenOldestUnresolved(t *testing.T) {
	fake := newFakeGH(t)
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		call := fake.callsTo(http.MethodPost, "/graphql")
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch call {
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"repo": map[string]any{"pullRequest": map[string]any{
					"reviewDecision": "CHANGES_REQUESTED",
					"reviewThreads": map[string]any{
						"nodes":    []any{map[string]any{"id": "latest-unresolved", "path": "main.go", "line": 2, "isResolved": false, "comments": map[string]any{"nodes": []any{}}}},
						"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "latest-start"},
					},
				}}},
			})
		case 2:
			if !strings.Contains(string(body), `before:\"latest-start\"`) && !strings.Contains(string(body), `before:"latest-start"`) {
				t.Fatalf("older review query missing before cursor, body=%s", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"repo": map[string]any{"pullRequest": map[string]any{
					"reviewDecision": "CHANGES_REQUESTED",
					"reviewThreads": map[string]any{
						"nodes":    []any{map[string]any{"id": "older", "path": "old.go", "line": 1, "isResolved": false, "comments": map[string]any{"nodes": []any{}}}},
						"pageInfo": map[string]any{"hasPreviousPage": true, "startCursor": "older-start"},
					},
				}}},
			})
		default:
			t.Fatalf("unexpected graphql call %d", call)
		}
	})
	p := newProviderForTest(t, fake)
	review, err := p.FetchReviewThreads(ctx(), ports.SCMPRRef{Repo: ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "r", Repo: "o/r"}, Number: 1})
	if err != nil {
		t.Fatalf("FetchReviewThreads: %v", err)
	}
	if got := fake.callsTo(http.MethodPost, "/graphql"); got != githubReviewThreadMaxPages {
		t.Fatalf("graphql calls = %d, want capped at %d", got, githubReviewThreadMaxPages)
	}
	if !review.Partial {
		t.Fatalf("review Partial = false, want true because pagination remains bounded")
	}
	if len(review.Threads) != 2 || review.Threads[0].ID != "older" || review.Threads[1].ID != "latest-unresolved" {
		t.Fatalf("threads order = %#v", review.Threads)
	}
}

// installCheckRunsFake serves the per-commit check-runs endpoint exactly the way
// GitHub does for ETag purposes: 304 when the representation GitHub would return
// for the caller's per_page is unchanged, otherwise 200 with a fresh ETag. The
// authoritative full run list is held behind mu so a test can pivot one run's
// status between calls. This models the real GitHub contract, where the ETag
// covers only the returned page (which is why the old per_page=1 bug existed).
func installCheckRunsFake(t *testing.T, f *fakeGH, owner, repo, sha string, mu *sync.Mutex, runs *[]map[string]any) {
	t.Helper()
	path := repoPath(owner, repo, "commits", sha, "check-runs")
	f.on(http.MethodGet, path, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		perPage := 100
		if q := r.URL.Query().Get("per_page"); q != "" {
			if n, err := strconv.Atoi(q); err == nil && n > 0 {
				perPage = n
			}
		}
		shown := *runs
		if perPage < len(shown) {
			shown = (*runs)[:perPage]
		}
		body, _ := json.Marshal(map[string]any{"total_count": len(*runs), "check_runs": shown})
		sum := sha256.Sum256(body)
		etag := fmt.Sprintf(`W/"%x"`, sum)
		if r.Header.Get("If-None-Match") == etag {
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", etag)
		_, _ = w.Write(body)
	})
}

// TestCommitChecksGuard_OtherRunTransitionInvalidatesGuard is a regression test
// for the "completed checks remain pending" bug: the guard used to condition on
// per_page=1, so GitHub's ETag only covered the first returned run. When a
// DIFFERENT workflow finished, the single-item representation was unchanged and
// GitHub answered 304, leaving AO stuck on "Checks running" until the five-minute
// forced refresh. The guard must now track the complete run set.
func TestCommitChecksGuard_OtherRunTransitionInvalidatesGuard(t *testing.T) {
	f := newFakeGH(t)
	const owner, repo, sha = "octocat", "hello", "abc123"
	var mu sync.Mutex
	runs := []map[string]any{
		{"id": 1, "name": "lint", "status": "completed", "conclusion": "success"},
		{"id": 2, "name": "test", "status": "in_progress", "conclusion": ""},
	}
	installCheckRunsFake(t, f, owner, repo, sha, &mu, &runs)
	p := newProviderForTest(t, f)
	repoRef := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: owner, Name: repo, Repo: owner + "/" + repo}

	// First poll: no cached ETag, must be a fresh fetch -> NotModified=false.
	res, err := p.CommitChecksGuard(ctx(), repoRef, sha, "")
	if err != nil {
		t.Fatalf("first CommitChecksGuard: %v", err)
	}
	if res.NotModified {
		t.Fatal("first poll reported NotModified with no cached ETag")
	}
	if res.ETag == "" {
		t.Fatal("first poll returned an empty ETag")
	}

	// Second poll: representation unchanged -> 304 -> NotModified=true.
	res, err = p.CommitChecksGuard(ctx(), repoRef, sha, res.ETag)
	if err != nil {
		t.Fatalf("unchanged CommitChecksGuard: %v", err)
	}
	if !res.NotModified {
		t.Fatal("unchanged check-runs representation reported NotModified=false")
	}

	// Third poll: the FIRST returned run is stable, but a DIFFERENT run
	// transitions in_progress -> completed. With the old per_page=1 guard this
	// returned 304 and AO kept "Checks running". With the complete-representation
	// guard the full body changed, so GitHub sends a fresh ETag -> NotModified=false.
	mu.Lock()
	runs = []map[string]any{
		{"id": 1, "name": "lint", "status": "completed", "conclusion": "success"},
		{"id": 2, "name": "test", "status": "completed", "conclusion": "success"},
	}
	mu.Unlock()
	res, err = p.CommitChecksGuard(ctx(), repoRef, sha, res.ETag)
	if err != nil {
		t.Fatalf("transitioned CommitChecksGuard: %v", err)
	}
	if res.NotModified {
		t.Fatal("guard stayed NotModified after a non-first run transitioned (per_page=1 regression)")
	}
}

// TestCommitChecksGuard_PaginatedFingerprintInvalidatesLaterPageRun verifies the
// paginated path: when a commit carries more than one page of check runs, the
// guard fingerprints the complete set so a transition on a LATER page (invisible
// to the first page's ETag) still invalidates the guard.
func TestCommitChecksGuard_PaginatedFingerprintInvalidatesLaterPageRun(t *testing.T) {
	f := newFakeGH(t)
	const owner, repo, sha = "octocat", "hello", "abc123"
	path := repoPath(owner, repo, "commits", sha, "check-runs")

	var mu sync.Mutex
	// 150 runs: page 1 holds runs 1..100, page 2 holds 101..150. The first-page
	// ETag only reflects runs 1..100; the transition happens on a page-2 run.
	page1 := make([]map[string]any, 0, githubCheckRunsPageSize)
	for i := 1; i <= 100; i++ {
		page1 = append(page1, map[string]any{"id": i, "name": fmt.Sprintf("job-%d", i), "status": "completed", "conclusion": "success"})
	}
	page2 := make([]map[string]any, 0, 50)
	for i := 101; i <= 150; i++ {
		status, conclusion := "completed", "success"
		if i == 150 {
			// The run whose transition the first page's ETag cannot see.
			status, conclusion = "in_progress", ""
		}
		page2 = append(page2, map[string]any{"id": i, "name": fmt.Sprintf("job-%d", i), "status": status, "conclusion": conclusion})
	}
	state := &struct {
		page1 []map[string]any
		page2 []map[string]any
	}{page1: page1, page2: page2}

	f.on(http.MethodGet, path, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		pageNum := 1
		if q := r.URL.Query().Get("page"); q != "" {
			if n, err := strconv.Atoi(q); err == nil && n > 0 {
				pageNum = n
			}
		}
		var shown []map[string]any
		switch pageNum {
		case 1:
			shown = state.page1
		case 2:
			shown = state.page2
		}
		body, _ := json.Marshal(map[string]any{"total_count": 150, "check_runs": shown})
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("ETag", fmt.Sprintf(`W/"%x"`, sha256.Sum256(body)))
		_, _ = w.Write(body)
	})
	p := newProviderForTest(t, f)
	repoRef := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: owner, Name: repo, Repo: owner + "/" + repo}

	res, err := p.CommitChecksGuard(ctx(), repoRef, sha, "")
	if err != nil {
		t.Fatalf("first paginated guard: %v", err)
	}
	if res.NotModified {
		t.Fatal("first paginated poll reported NotModified")
	}
	firstFingerprint := res.ETag

	// Unchanged set -> NotModified=true.
	res, err = p.CommitChecksGuard(ctx(), repoRef, sha, firstFingerprint)
	if err != nil {
		t.Fatalf("unchanged paginated guard: %v", err)
	}
	if !res.NotModified {
		t.Fatal("unchanged page-2 content reported NotModified=false")
	}

	// Only a page-2 run transitions; page 1 (whose ETag page-1 callers would see)
	// is untouched. The fingerprint over the whole set must change.
	mu.Lock()
	state.page2[49] = map[string]any{"id": 150, "name": "job-150", "status": "completed", "conclusion": "success"}
	mu.Unlock()
	res, err = p.CommitChecksGuard(ctx(), repoRef, sha, firstFingerprint)
	if err != nil {
		t.Fatalf("transitioned paginated guard: %v", err)
	}
	if res.NotModified {
		t.Fatal("guard stayed NotModified after a page-2 run transitioned (fingerprint bug)")
	}
}

// A ref the batch query cannot resolve (null pullRequest — deleted repo,
// revoked access, dead rename redirect) yields a positionally aligned
// Fetched=false placeholder carrying ErrNotFound, so the observer can log the
// permanent miss at Debug instead of warning every tick.
func TestFetchPullRequestsStampsNotFoundPlaceholder(t *testing.T) {
	fake := newFakeGH(t)
	fx := basePRFixture()
	var pr map[string]any
	fx.prData(func(m map[string]any) { pr = m })
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"pr0": map[string]any{"pullRequest": nil},
				"pr1": map[string]any{"pullRequest": pr},
			},
		})
	})
	p := newProviderForTest(t, fake)
	repoGone := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "gone", Name: "repo", Repo: "gone/repo"}
	repoOK := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"}
	obs, err := p.FetchPullRequests(ctx(), []ports.SCMPRRef{
		{Repo: repoGone, Number: 7, URL: "https://github.com/gone/repo/pull/7"},
		{Repo: repoOK, Number: 42},
	})
	if err != nil {
		t.Fatalf("FetchPullRequests: %v", err)
	}
	if len(obs) != 2 {
		t.Fatalf("observations = %d, want 2 (positionally aligned)", len(obs))
	}
	if obs[0].Fetched || !errors.Is(obs[0].Error, ports.ErrSCMNotFound) {
		t.Fatalf("missing PR placeholder = Fetched:%v Error:%v, want Fetched=false wrapping ErrSCMNotFound", obs[0].Fetched, obs[0].Error)
	}
	if obs[0].Repo != "gone/repo" || obs[0].PR.Number != 7 {
		t.Fatalf("placeholder identity = %s#%d, want gone/repo#7", obs[0].Repo, obs[0].PR.Number)
	}
	if !obs[1].Fetched || obs[1].PR.Number != 42 {
		t.Fatalf("aligned hit = Fetched:%v #%d, want fetched #42 at index 1", obs[1].Fetched, obs[1].PR.Number)
	}
}

// TestMergeabilityObservation_UnstableOutranksBlockers pins issue #2401: an
// UNSTABLE PR is mergeable-with-a-failing-optional-check, so it must NOT be
// downgraded to blocked by the ci/review/draft blockers. doc.go rule (3) beats
// rules (5) and (6), matching the mergeabilityFromGraphQL sibling.
func TestMergeabilityObservation_UnstableOutranksBlockers(t *testing.T) {
	cases := []struct {
		name         string
		mergeable    string
		state        string
		ci           string
		review       string
		draft        bool
		merged       bool
		want         domain.Mergeability
		wantBlockers []string
		wantBehind   bool
	}{
		{
			// The repro from the issue: optional codecov fails, rollup is
			// FAILURE (-> ci failing), review approved, GitHub still merges.
			name:      "unstable with failing ci stays unstable",
			mergeable: "MERGEABLE", state: "UNSTABLE",
			ci:     string(domain.CIFailing),
			review: string(domain.ReviewApproved),
			want:   domain.MergeUnstable,
		},
		{
			name:      "unstable with changes requested stays unstable",
			mergeable: "MERGEABLE", state: "UNSTABLE",
			ci:     string(domain.CIPassing),
			review: string(domain.ReviewChangesRequest),
			want:   domain.MergeUnstable,
		},
		{
			// Issue #397: the failing check behind UNSTABLE is a superseded
			// red whose name's latest run is green, so the latest-per-name
			// aggregate is passing and GitHub itself serves the head as
			// mergeable — the gate must follow.
			name:      "unstable over a green latest-per-name aggregate is mergeable",
			mergeable: "MERGEABLE", state: "UNSTABLE",
			ci:     string(domain.CIPassing),
			review: string(domain.ReviewApproved),
			want:   domain.MergeMergeable,
		},
		{
			name:      "unstable with pending ci stays unstable",
			mergeable: "MERGEABLE", state: "UNSTABLE",
			ci:     string(domain.CIPending),
			review: string(domain.ReviewApproved),
			want:   domain.MergeUnstable,
		},
		{
			name:      "unstable over a green aggregate still blocks on draft",
			mergeable: "MERGEABLE", state: "UNSTABLE",
			ci:     string(domain.CIPassing),
			review: string(domain.ReviewApproved),
			draft:  true,
			want:   domain.MergeUnstable,
		},
		{
			name:      "unstable behind base keeps the behind_base signal",
			mergeable: "MERGEABLE", state: "BEHIND_BASE",
			ci:         string(domain.CIFailing),
			want:       domain.MergeBlocked,
			wantBehind: true, wantBlockers: []string{"behind_base", "ci_failing"},
		},
		// Regressions guarded: the non-UNSTABLE paths must be untouched.
		{
			name:      "conflicting still wins",
			mergeable: "CONFLICTING", state: "DIRTY",
			want: domain.MergeConflicting, wantBlockers: []string{"conflicts"},
		},
		{
			name:      "blocked by provider still collects every blocker",
			mergeable: "MERGEABLE", state: "BLOCKED",
			ci: string(domain.CIFailing), review: string(domain.ReviewChangesRequest), draft: true,
			want:         domain.MergeBlocked,
			wantBlockers: []string{"blocked_by_provider", "draft", "ci_failing", "changes_requested"},
		},
		{
			name:      "clean + failing ci still blocks",
			mergeable: "MERGEABLE", state: "CLEAN",
			ci:   string(domain.CIFailing),
			want: domain.MergeBlocked, wantBlockers: []string{"ci_failing"},
		},
		{
			name:      "clean + approved is mergeable",
			mergeable: "MERGEABLE", state: "CLEAN",
			ci: string(domain.CIPassing), review: string(domain.ReviewApproved),
			want: domain.MergeMergeable,
		},
		// A merged PR has no mergeability: GitHub keeps serving its cached
		// mergeable/mergeStateStatus after the merge, so the conflict branch
		// must be unreachable for one and no verdict may leak either.
		{
			name:      "merged PR with stale conflicting cache is unknown",
			mergeable: "CONFLICTING", state: "DIRTY",
			merged: true,
			want:   domain.MergeUnknown,
		},
		{
			name:      "merged PR with clean signals stays unknown",
			mergeable: "MERGEABLE", state: "CLEAN",
			ci: string(domain.CIPassing), review: string(domain.ReviewApproved),
			merged: true,
			want:   domain.MergeUnknown,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := mergeabilityObservation(tc.mergeable, tc.state, tc.ci, tc.review, tc.draft, tc.merged)
			if got.State != string(tc.want) {
				t.Fatalf("State = %q, want %q", got.State, tc.want)
			}
			if got.Mergeable != (tc.want == domain.MergeMergeable) {
				t.Fatalf("Mergeable = %v for state %q", got.Mergeable, got.State)
			}
			if got.Conflict != (tc.want == domain.MergeConflicting) {
				t.Fatalf("Conflict = %v for state %q", got.Conflict, got.State)
			}
			if got.BehindBase != tc.wantBehind {
				t.Fatalf("BehindBase = %v, want %v", got.BehindBase, tc.wantBehind)
			}
			if tc.wantBlockers == nil {
				if len(got.Blockers) != 0 {
					t.Fatalf("Blockers = %v, want none", got.Blockers)
				}
				return
			}
			if strings.Join(got.Blockers, ",") != strings.Join(tc.wantBlockers, ",") {
				t.Fatalf("Blockers = %v, want %v", got.Blockers, tc.wantBlockers)
			}
		})
	}
}

// A branch lookup asks GitHub to filter by head owner:branch in one request,
// so a repository's other open PRs are never paged through. It keeps each
// PR's author, which decides whether AO may attach it.
func TestListOpenPRsByBranchFiltersOnTheServer(t *testing.T) {
	f := newFakeGH(t)
	var query url.Values
	f.on(http.MethodGet, "/repos/acme/repo/pulls", func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.Query()
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"number": 7, "html_url": "https://github.com/acme/repo/pull/7", "state": "open",
			"user": map[string]any{"login": "alice"},
			"head": map[string]any{"ref": "ao/x/fix", "repo": map[string]any{"full_name": "acme/repo"}},
			"base": map[string]any{"ref": "main", "repo": map[string]any{"full_name": "acme/repo"}},
		}})
	})
	p := newProviderForTest(t, f)

	prs, err := p.ListOpenPRsByBranch(ctx(), ports.SCMRepo{Provider: "github", Owner: "acme", Name: "repo", Repo: "acme/repo"}, "ao/x/fix")
	if err != nil {
		t.Fatal(err)
	}
	if query.Get("head") != "acme:ao/x/fix" || query.Get("state") != "open" {
		t.Fatalf("query = %v, want head=acme:ao/x/fix state=open", query)
	}
	if len(prs) != 1 || prs[0].HTMLURL != "https://github.com/acme/repo/pull/7" || prs[0].SourceBranch != "ao/x/fix" || prs[0].Author != "alice" {
		t.Fatalf("prs = %+v", prs)
	}
	if n := f.callsTo(http.MethodGet, "/repos/acme/repo/pulls"); n != 1 {
		t.Fatalf("list requests = %d, want 1", n)
	}
}

func TestFetchReviewThreadsBatchServesRefsFromOneQuery(t *testing.T) {
	fake := newFakeGH(t)
	fake.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `pr0: repository(owner:`) || !strings.Contains(string(body), `pr1: repository(owner:`) {
			t.Fatalf("batch query should carry one alias per ref, body=%s", body)
		}
		if !strings.Contains(string(body), "reviewThreads(last:50)") || !strings.Contains(string(body), "isOutdated") {
			t.Fatalf("batch query should fetch the latest thread window, body=%s", body)
		}
		if strings.Contains(string(body), "before:") {
			t.Fatalf("batch query should fetch the latest window first, body=%s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"pr0": map[string]any{"pullRequest": map[string]any{
					"reviewDecision": "CHANGES_REQUESTED",
					"reviewSummaries": map[string]any{"nodes": []any{map[string]any{
						"id": "review-1", "state": "CHANGES_REQUESTED", "url": "https://github.com/o/r/pull/1#pullrequestreview-1",
						"submittedAt": "2026-06-15T00:00:00Z", "body": "fix", "commit": map[string]any{"oid": "head-sha-1"},
						"author": map[string]any{"login": "alice", "__typename": "User"},
					}}},
					"reviewThreads": map[string]any{"nodes": []any{map[string]any{"id": "t-batch", "path": "main.go", "line": 2, "isResolved": false, "comments": map[string]any{"nodes": []any{map[string]any{
						"id": "c1", "body": "fix", "url": "https://github.com/o/r/pull/1#discussion_r1", "pullRequestReview": map[string]any{"databaseId": float64(42)}, "author": map[string]any{"login": "alice", "__typename": "User"},
					}}}}}, "pageInfo": map[string]any{"hasPreviousPage": false}},
				}},
				"pr1": nil,
			},
		})
	})
	p := newProviderForTest(t, fake)
	repo := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "r", Repo: "o/r"}
	got, err := p.FetchReviewThreadsBatch(ctx(), []ports.SCMPRRef{
		{Repo: repo, Number: 1, URL: "https://github.com/o/r/pull/1"},
		{Repo: repo, Number: 2, URL: "https://github.com/o/r/pull/2"},
	})
	if err != nil {
		t.Fatalf("FetchReviewThreadsBatch: %v", err)
	}
	if got := fake.callsTo(http.MethodPost, "/graphql"); got != 1 {
		t.Fatalf("graphql calls = %d, want one query for both refs", got)
	}
	if len(got) != 2 {
		t.Fatalf("results = %d, want one per ref", len(got))
	}
	if got[0].Error != nil {
		t.Fatalf("ref 0 unexpectedly failed: %v", got[0].Error)
	}
	if got[0].Decision != string(domain.ReviewChangesRequest) || len(got[0].Threads) != 1 || got[0].Threads[0].ID != "t-batch" || got[0].Threads[0].Line != 2 {
		t.Fatalf("ref 0 review facts = %#v", got[0])
	}
	if len(got[0].Threads[0].Comments) != 1 || got[0].Threads[0].Comments[0].ReviewID != "42" {
		t.Fatalf("ref 0 thread comments = %#v", got[0].Threads[0].Comments)
	}
	if len(got[0].Reviews) != 1 || got[0].Reviews[0].Author != "alice" || got[0].Reviews[0].TargetSHA != "head-sha-1" {
		t.Fatalf("ref 0 review summaries = %#v", got[0].Reviews)
	}
	// A ref missing from the response is a per-ref failure, not a batch one.
	if !errors.Is(got[1].Error, ErrNotFound) {
		t.Fatalf("missing ref error = %v, want ErrNotFound", got[1].Error)
	}
	if got[1].Threads != nil || got[1].Decision != "" {
		t.Fatalf("failed ref must carry no facts: %#v", got[1])
	}
}

func TestFetchReviewThreadsBatchRejectsOversizedBatches(t *testing.T) {
	fake := newFakeGH(t)
	p := newProviderForTest(t, fake)
	repo := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "r", Repo: "o/r"}
	refs := make([]ports.SCMPRRef, reviewThreadsBatchLimit+1)
	for i := range refs {
		refs[i] = ports.SCMPRRef{Repo: repo, Number: i + 1}
	}
	if _, err := p.FetchReviewThreadsBatch(ctx(), refs); err == nil {
		t.Fatal("oversized batch accepted")
	}
}

// scanGraphQLSelectionDepth lexes a GraphQL document (strings skipped) and
// returns the brace depth after each line. A per-ref batch line must hand the
// document back at depth 1 — exactly inside query's selection set — so an
// unbalanced ref line cannot leave repository open, nest the next alias
// inside it, and strand the parser inside query at EOF (the "Expected NAME,
// actual: (none)" batch regression).
func scanGraphQLSelectionDepth(t *testing.T, doc string) []int {
	t.Helper()
	var depths []int
	depth := 0
	inString := false
	for i := 0; i < len(doc); i++ {
		c := doc[i]
		if inString {
			switch c {
			case '\\':
				i++
			case '"':
				inString = false
			}
			continue
		}
		switch c {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth < 0 {
				t.Fatalf("document closes a selection set that was never opened at byte %d:\n%s", i, doc)
			}
		}
		if c == '\n' || i == len(doc)-1 {
			depths = append(depths, depth)
		}
	}
	return depths
}

func TestBuildReviewThreadsBatchQueryDocumentIsValid(t *testing.T) {
	repo := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "r", Repo: "o/r"}
	for _, n := range []int{0, 1, 2, 25} {
		refs := make([]ports.SCMPRRef, n)
		for i := range refs {
			refs[i] = ports.SCMPRRef{Repo: repo, Number: i + 1}
		}
		query, aliases := buildReviewThreadsBatchQuery(refs)
		if len(aliases) != n {
			t.Fatalf("%d refs: aliases = %d, want %d", n, len(aliases), n)
		}
		for i, alias := range aliases {
			if alias != fmt.Sprintf("pr%d", i) || !strings.Contains(query, alias+": repository(owner:") {
				t.Fatalf("%d refs: alias %d = %q missing from document:\n%s", n, i, alias, query)
			}
		}
		depths := scanGraphQLSelectionDepth(t, query)
		if len(depths) != n+2 {
			t.Fatalf("%d refs: document has %d lines, want %d (query{, refs, }):\n%s", n, len(depths), n+2, query)
		}
		// Each ref line must leave the document exactly inside query's
		// selection set; the document must end fully closed.
		for line := 1; line <= n; line++ {
			if d := depths[line]; d != 1 {
				t.Fatalf("%d refs: depth after ref line %d = %d, want 1 (query's selection set):\n%s", n, line+1, d, query)
			}
		}
		if got := depths[len(depths)-1]; got != 0 {
			t.Fatalf("%d refs: document ends at depth %d, want 0 (fully closed):\n%s", n, got, query)
		}
	}
}

// reviewThreadsSelection returns the reviewThreads selection set of a review
// threads query — from its opening brace through pageInfo — with connection
// arguments and whitespace removed, so the single-ref and batched builders
// can be compared.
func reviewThreadsSelection(query string) string {
	start := strings.Index(query, "reviewThreads(")
	if start < 0 {
		return ""
	}
	rest := query[start:]
	open := strings.Index(rest, "){")
	end := strings.Index(rest, "pageInfo{ hasPreviousPage startCursor }")
	if open < 0 || end < open {
		return ""
	}
	return strings.Join(strings.Fields(rest[open+1:end+len("pageInfo{ hasPreviousPage startCursor }")]), " ")
}

// pageInfo belongs to the reviewThreads connection, as in the single-ref
// query. On a thread node GitHub rejects the whole batch ("Field 'pageInfo'
// doesn't exist on type 'PullRequestReviewThread'"), which the brace-balance
// check above does not catch.
func TestBuildReviewThreadsBatchQueryMatchesSingleRefThreadSelection(t *testing.T) {
	repo := ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "o", Name: "r", Repo: "o/r"}
	ref := ports.SCMPRRef{Repo: repo, Number: 1}
	single := buildReviewThreadsQuery(ref, "", true)
	batch, _ := buildReviewThreadsBatchQuery([]ports.SCMPRRef{ref})
	want, got := reviewThreadsSelection(single), reviewThreadsSelection(batch)
	if want == "" || got != want {
		t.Fatalf("batched reviewThreads selection = %q, want the single-ref one %q:\n%s", got, want, batch)
	}
}

// A repository moved to another owner still answers under its old name
// through GitHub's redirect, but the head filter matches only the current
// owner. An empty answer is asked again once under the owner GitHub reports.
func TestListOpenPRsByBranchFollowsATransferredRepositorysOwner(t *testing.T) {
	f := newFakeGH(t)
	var heads []string
	f.on(http.MethodGet, "/repos/oldorg/repo/pulls", func(w http.ResponseWriter, r *http.Request) {
		head := r.URL.Query().Get("head")
		heads = append(heads, head)
		if head != "neworg:ao/x/fix" {
			_ = json.NewEncoder(w).Encode([]any{})
			return
		}
		_ = json.NewEncoder(w).Encode([]map[string]any{{
			"number": 7, "html_url": "https://github.com/neworg/repo/pull/7", "state": "open",
			"user": map[string]any{"login": "alice"},
			"head": map[string]any{"ref": "ao/x/fix", "repo": map[string]any{"full_name": "neworg/repo"}},
			"base": map[string]any{"ref": "main", "repo": map[string]any{"full_name": "neworg/repo"}},
		}})
	})
	f.on(http.MethodGet, "/repos/oldorg/repo", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"full_name": "neworg/repo", "owner": map[string]any{"login": "neworg"}})
	})
	p := newProviderForTest(t, f)

	prs, err := p.ListOpenPRsByBranch(ctx(), ports.SCMRepo{Provider: "github", Owner: "oldorg", Name: "repo", Repo: "oldorg/repo"}, "ao/x/fix")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(heads, ",") != "oldorg:ao/x/fix,neworg:ao/x/fix" {
		t.Fatalf("head filters = %v, want the old owner then the current one", heads)
	}
	if len(prs) != 1 || prs[0].HTMLURL != "https://github.com/neworg/repo/pull/7" || prs[0].Author != "alice" {
		t.Fatalf("prs = %+v", prs)
	}
}

// A branch with no PR yet costs no second listing when the owner has not
// changed. The owner is remembered, so a repeat lookup does not read the
// repository again, while a failed read keeps the empty answer and is retried.
func TestListOpenPRsByBranchEmptyWithoutATransfer(t *testing.T) {
	for name, tc := range map[string]struct {
		repoHandler http.HandlerFunc
		repoReads   int
	}{
		"same owner": {repoHandler: func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"owner": map[string]any{"login": "Acme"}})
		}, repoReads: 1},
		"read fails": {repoHandler: func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
		}, repoReads: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeGH(t)
			f.on(http.MethodGet, "/repos/acme/repo/pulls", func(w http.ResponseWriter, _ *http.Request) {
				_ = json.NewEncoder(w).Encode([]any{})
			})
			f.on(http.MethodGet, "/repos/acme/repo", tc.repoHandler)
			p := newProviderForTest(t, f)
			for range 2 {
				prs, err := p.ListOpenPRsByBranch(ctx(), ports.SCMRepo{Provider: "github", Owner: "acme", Name: "repo", Repo: "acme/repo"}, "ao/x/fix")
				if err != nil || len(prs) != 0 {
					t.Fatalf("prs=%+v err=%v", prs, err)
				}
			}
			if n := f.callsTo(http.MethodGet, "/repos/acme/repo/pulls"); n != 2 {
				t.Fatalf("list requests = %d, want one per lookup", n)
			}
			if n := f.callsTo(http.MethodGet, "/repos/acme/repo"); n != tc.repoReads {
				t.Fatalf("repository reads = %d, want %d", n, tc.repoReads)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Synthetic transport tests: a fake RoundTripper proves the client's limited
// retry/backoff for idempotent read refreshes with no network at all.
// ---------------------------------------------------------------------------

type transportStep struct {
	err    error
	status int
	body   string
}

type scriptedTransport struct {
	mu    sync.Mutex
	steps []transportStep
	calls int
}

func (s *scriptedTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	i := s.calls - 1
	if i >= len(s.steps) {
		i = len(s.steps) - 1
	}
	step := s.steps[i]
	if step.err != nil {
		return nil, step.err
	}
	return &http.Response{
		StatusCode: step.status,
		Body:       io.NopCloser(strings.NewReader(step.body)),
		Header:     http.Header{},
		Request:    r,
	}, nil
}

func (s *scriptedTransport) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func newScriptedClient(t *testing.T, steps []transportStep) (*Client, *scriptedTransport) {
	t.Helper()
	tr := &scriptedTransport{steps: steps}
	c := NewClient(ClientOptions{
		HTTPClient: &http.Client{Transport: tr},
		Token:      StaticTokenSource("tkn-test"),
	})
	return c, tr
}

func TestClientReadRetryRecoversFromTransportError(t *testing.T) {
	c, tr := newScriptedClient(t, []transportStep{
		{err: errors.New("read: connection reset by peer")},
		{status: http.StatusOK, body: `[{"number":1}]`},
	})
	resp, err := c.doRESTWithETag(context.Background(), "/repos/o/r/pulls", nil, "")
	if err != nil {
		t.Fatalf("doRESTWithETag err = %v, want recovery on the retry", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("StatusCode = %d, want 200", resp.StatusCode)
	}
	if got := tr.count(); got != 2 {
		t.Fatalf("round trips = %d, want 2", got)
	}
}

func TestClientReadRetryRecoversFromTransient5xx(t *testing.T) {
	c, tr := newScriptedClient(t, []transportStep{
		{status: http.StatusServiceUnavailable, body: `{"message":"Server error"}`},
		{status: http.StatusOK, body: `[{"number":2}]`},
	})
	resp, err := c.doREST(context.Background(), http.MethodGet, "/repos/o/r/pulls", nil, nil)
	if err != nil {
		t.Fatalf("doREST err = %v, want recovery on the retry", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("StatusCode = %d, want 200", resp.StatusCode)
	}
	if got := tr.count(); got != 2 {
		t.Fatalf("round trips = %d, want 2", got)
	}
}

func TestClientMutationIsNotRetriedOnTransient5xx(t *testing.T) {
	c, tr := newScriptedClient(t, []transportStep{
		{status: http.StatusServiceUnavailable, body: `{"message":"Server error"}`},
	})
	_, err := c.doREST(context.Background(), http.MethodPost, "/repos/o/r/pulls/42/comments", nil, map[string]any{"body": "hi"})
	if err == nil {
		t.Fatalf("doREST POST err = nil, want the 503 to surface")
	}
	if got := tr.count(); got != 1 {
		t.Fatalf("round trips = %d, want 1 (mutations never retry)", got)
	}
}

func TestClientReadIsNotRetriedOnRateLimit(t *testing.T) {
	c, tr := newScriptedClient(t, []transportStep{
		{status: http.StatusTooManyRequests, body: `{"message":"API rate limit exceeded"}`},
	})
	_, err := c.doRESTWithETag(context.Background(), "/repos/o/r/pulls", nil, "")
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("err = %v, want ErrRateLimited", err)
	}
	if got := tr.count(); got != 1 {
		t.Fatalf("round trips = %d, want 1 (rate-limit backoff belongs to the caller's cooldown)", got)
	}
}

func TestClientReadIsNotRetriedOnNotFound(t *testing.T) {
	c, tr := newScriptedClient(t, []transportStep{
		{status: http.StatusNotFound, body: `{"message":"Not Found"}`},
	})
	_, err := c.doRESTWithETag(context.Background(), "/repos/o/r/pulls", nil, "")
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v, want ErrNotFound", err)
	}
	if got := tr.count(); got != 1 {
		t.Fatalf("round trips = %d, want 1", got)
	}
}
