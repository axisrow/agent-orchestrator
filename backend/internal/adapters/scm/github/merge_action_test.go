package github

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func validMergeRequest() ports.SCMMergeRequest {
	return ports.SCMMergeRequest{
		PR: ports.SCMPRRef{
			Repo:   ports.SCMRepo{Provider: "github", Host: "github.com", Owner: "octocat", Name: "hello", Repo: "octocat/hello"},
			Number: 42,
			URL:    "https://github.com/octocat/hello/pull/42",
		},
		ExpectedHeadSHA: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Method:          ports.SCMMergeSquash,
	}
}

func TestMergePullRequest_UsesSquashAndExpectedHead(t *testing.T) {
	f := newFakeGH(t)
	f.on(http.MethodPut, "/repos/octocat/hello/pulls/42/merge", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			SHA         string `json:"sha"`
			MergeMethod string `json:"merge_method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if body.SHA != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" || body.MergeMethod != "squash" {
			t.Fatalf("body = %#v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"sha": "merge-sha", "merged": true, "message": "merged"})
	})

	got, err := newProviderForTest(t, f).MergePullRequest(ctx(), validMergeRequest())
	if err != nil {
		t.Fatal(err)
	}
	if got.MergeCommitSHA != "merge-sha" {
		t.Fatalf("result = %#v", got)
	}
}

func TestMergePullRequest_MapsGitHubFailures(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   error
	}{
		{name: "not found", status: http.StatusNotFound, want: ports.ErrSCMNotFound},
		{name: "head changed", status: http.StatusConflict, want: ports.ErrSCMHeadChanged},
		{name: "merge blocked", status: http.StatusMethodNotAllowed, want: ports.ErrSCMNotMergeable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGH(t)
			f.on(http.MethodPut, "/repos/octocat/hello/pulls/42/merge", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": tc.name})
			})
			_, err := newProviderForTest(t, f).MergePullRequest(ctx(), validMergeRequest())
			if !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestMergePullRequest_RejectsIncompleteGuard(t *testing.T) {
	request := validMergeRequest()
	request.ExpectedHeadSHA = "abc"
	if _, err := newProviderForTest(t, newFakeGH(t)).MergePullRequest(ctx(), request); err == nil {
		t.Fatal("merge with invalid expected head succeeded")
	}
}

func TestRequestReview_PostsRequestedReviewer(t *testing.T) {
	f := newFakeGH(t)
	f.on(http.MethodPost, "/repos/octocat/hello/pulls/42/requested_reviewers", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Reviewers []string `json:"reviewers"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if len(body.Reviewers) != 1 || body.Reviewers[0] != "reviewer" {
			t.Fatalf("body = %#v", body)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	})

	err := newProviderForTest(t, f).RequestReview(ctx(), ports.SCMReviewRequest{
		PR:       validMergeRequest().PR,
		Reviewer: "@reviewer",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestResolveReviewThread_UsesGraphQLMutation(t *testing.T) {
	f := newFakeGH(t)
	f.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Query     string         `json:"query"`
			Variables map[string]any `json:"variables"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(body.Query, "resolveReviewThread") || body.Variables["threadId"] != "thread-1" {
			t.Fatalf("body = %#v", body)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"resolveReviewThread": map[string]any{"thread": map[string]any{"id": "thread-1", "isResolved": true}}}})
	})

	err := newProviderForTest(t, f).ResolveReviewThread(ctx(), ports.SCMReviewResolveRequest{
		PR:       validMergeRequest().PR,
		ThreadID: "thread-1",
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestResolveReviewThread_RejectsMissingResolutionConfirmation(t *testing.T) {
	f := newFakeGH(t)
	f.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"resolveReviewThread": map[string]any{
				"thread": map[string]any{"id": "thread-1"},
			}},
		})
	})

	err := newProviderForTest(t, f).ResolveReviewThread(ctx(), ports.SCMReviewResolveRequest{
		PR:       validMergeRequest().PR,
		ThreadID: "thread-1",
	})
	if err == nil || !strings.Contains(err.Error(), "not confirmed resolved") {
		t.Fatalf("error = %v, want a missing confirmation error", err)
	}
}

func TestResolveReviewThread_RejectsUnconfirmedMutation(t *testing.T) {
	f := newFakeGH(t)
	f.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"resolveReviewThread": map[string]any{"thread": nil}},
		})
	})

	err := newProviderForTest(t, f).ResolveReviewThread(ctx(), ports.SCMReviewResolveRequest{
		PR:       validMergeRequest().PR,
		ThreadID: "thread-1",
	})
	if err == nil || !strings.Contains(err.Error(), "returned no thread") {
		t.Fatalf("error = %v, want an unconfirmed mutation error", err)
	}
}

func TestResolveReviewThread_RejectsUnresolvedMutation(t *testing.T) {
	f := newFakeGH(t)
	f.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"resolveReviewThread": map[string]any{
				"thread": map[string]any{"id": "thread-1", "isResolved": false},
			}},
		})
	})

	err := newProviderForTest(t, f).ResolveReviewThread(ctx(), ports.SCMReviewResolveRequest{
		PR:       validMergeRequest().PR,
		ThreadID: "thread-1",
	})
	if err == nil || !strings.Contains(err.Error(), "not confirmed resolved") {
		t.Fatalf("error = %v, want an unresolved mutation error", err)
	}
}

func TestMarkPullRequestReadyForReview(t *testing.T) {
	for _, tc := range []struct {
		name      string
		draft     bool
		state     string
		stale     bool
		confirmed bool
		writes    int
		want      error
	}{
		{"promote", true, "OPEN", false, true, 1, nil},
		{"already ready", false, "OPEN", false, false, 0, nil},
		{"closed", true, "CLOSED", false, false, 0, ports.ErrSCMRejected},
		{"changed", true, "OPEN", true, false, 0, ports.ErrSCMHeadChanged},
		{"still draft", true, "OPEN", false, false, 1, ports.ErrSCMRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeGH(t)
			req := validMergeRequest()
			writes := 0
			f.on(http.MethodPost, "/graphql", func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Query     string
					Variables map[string]any
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Error(err)
					return
				}
				head := req.ExpectedHeadSHA
				if tc.stale {
					head = strings.Repeat("b", 40)
				}
				node := map[string]any{"id": "PR_test", "url": req.PR.URL, "state": tc.state, "isDraft": tc.draft, "headRefOid": head}
				field := "repository"
				if strings.Contains(body.Query, "markPullRequestReadyForReview") {
					writes++
					if body.Variables["id"] != "PR_test" {
						t.Errorf("wrong node %v", body.Variables)
					}
					field = "markPullRequestReadyForReview"
					node["isDraft"] = !tc.confirmed
					// A push can advance the head after the preflight read. The
					// mutation still reports whether the draft flag was cleared.
					node["headRefOid"] = strings.Repeat("c", 40)
				} else if body.Variables["owner"] != "octocat" || body.Variables["name"] != "hello" || body.Variables["number"] != float64(42) {
					t.Errorf("wrong query %v", body.Variables)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{field: map[string]any{"pullRequest": node}}})
			})
			err := newProviderForTest(t, f).MarkPullRequestReadyForReview(ctx(), req.PR, req.ExpectedHeadSHA)
			if !errors.Is(err, tc.want) || writes != tc.writes {
				t.Fatalf("got err=%v writes=%d", err, writes)
			}
		})
	}
}
