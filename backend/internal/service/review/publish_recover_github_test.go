package review

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/scm/github"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// The recovery lookup must read the provider's lists to the end before
// concluding a publication is absent (PR #408 follow-up). These tests drive
// the real GitHub adapter against a paginated fake GitHub over HTTP, so the
// republication decision runs through the exact wire path: a match buried on
// the second review page reconciles without a single POST, and a read error on
// the second page leaves the run uncertain — in both cases the fake GitHub
// records zero review POSTs.

const recoveryGitHubMarker = "<!-- ao-review-run:run-1 -->"

type paginatedGitHub struct {
	mu          sync.Mutex
	reviewPOSTs int
	reviews     http.HandlerFunc
	comments    http.HandlerFunc
}

func (f *paginatedGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/repos/acme/app/pulls/9/reviews" {
		f.mu.Lock()
		f.reviewPOSTs++
		f.mu.Unlock()
		// A republication must never happen in these scenarios; answer with
		// the outage shape so a violation is loud, not silent.
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	switch {
	case r.URL.Path == "/repos/acme/app/pulls/9/reviews" && f.reviews != nil:
		f.reviews(w, r)
	case r.URL.Path == "/repos/acme/app/issues/9/comments" && f.comments != nil:
		f.comments(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *paginatedGitHub) posts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reviewPOSTs
}

func fillerReviews(n int) []map[string]any {
	out := make([]map[string]any, 0, n)
	for i := range n {
		out = append(out, map[string]any{"id": 1000 + i, "body": fmt.Sprintf("an unrelated human review %d", i)})
	}
	return out
}

func githubTestProvider(t *testing.T, fake *paginatedGitHub) *github.Provider {
	t.Helper()
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	p, err := github.NewProvider(github.ProviderOptions{
		Token:              github.StaticTokenSource("tkn-test"),
		SkipTokenPreflight: true,
		HTTPClient:         srv.Client(),
		RESTBase:           srv.URL,
		GraphQLURL:         srv.URL + "/graphql",
		UserAgent:          "ao-review-recovery-test",
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	return p
}

// A publication whose marker sits on the second review page is reconciled and
// recorded without republishing: total review POSTs at the provider: 0.
func TestRecoveryReconcilesReviewFoundOnSecondGitHubPage(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, uncertainRun())
	fake := &paginatedGitHub{
		reviews: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" {
				_ = json.NewEncoder(w).Encode([]map[string]any{
					{"id": 9500, "body": "The saved review text.\n\n" + recoveryGitHubMarker, "html_url": "https://github.com/acme/app/pull/9#review-9500", "state": "COMMENTED"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(fillerReviews(100))
		},
		comments: func(w http.ResponseWriter, _ *http.Request) {
			t.Errorf("conversation comments read after the review list already matched")
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		},
	}
	svc := autoTestService(t, st, githubTestProvider(t, fake))

	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatalf("RecoverUncertainPublications: %v", err)
	}
	st.mu.Lock()
	got := st.run
	st.mu.Unlock()
	if got.PublishState != domain.ReviewPublishPublished || got.GithubReviewID != "9500" || got.GithubReviewState != domain.GithubReviewState("COMMENTED") {
		t.Fatalf("run = publish %q id %q state %q, want the page-2 review reconciled", got.PublishState, got.GithubReviewID, got.GithubReviewState)
	}
	if fake.posts() != 0 {
		t.Fatalf("review POSTs = %d, want 0: the found publication must reconcile, not repost", fake.posts())
	}
	if got.PublishAttempts != 0 {
		t.Fatalf("attempts = %d, want reconciliation to charge no POST budget", got.PublishAttempts)
	}
}

// A read error on the second page is an incomplete scan: the run stays
// uncertain and nothing is republished — zero review POSTs.
func TestRecoveryKeepsUncertainWhenGitHubPageReadFails(t *testing.T) {
	st := &fakeStore{ok: true}
	seedRecoveryRun(st, uncertainRun())
	fake := &paginatedGitHub{
		reviews: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("page") == "2" {
				http.Error(w, "boom", http.StatusBadGateway)
				return
			}
			_ = json.NewEncoder(w).Encode(fillerReviews(100))
		},
	}
	svc := autoTestService(t, st, githubTestProvider(t, fake))

	if err := svc.RecoverUncertainPublications(context.Background()); err != nil {
		t.Fatalf("RecoverUncertainPublications: %v", err)
	}
	st.mu.Lock()
	got := st.run
	st.mu.Unlock()
	if got.PublishState != domain.ReviewPublishUncertain || !strings.Contains(got.PublishError, "publication check failed") {
		t.Fatalf("run = publish %q err %q, want uncertain with the incomplete-read reason", got.PublishState, got.PublishError)
	}
	if fake.posts() != 0 {
		t.Fatalf("review POSTs = %d, want 0: an incomplete read never permits a republication", fake.posts())
	}
}
