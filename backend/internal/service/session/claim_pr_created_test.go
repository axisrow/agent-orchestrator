package session

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// createdAtSCM reports a provider creation time and author for chosen PR numbers.
type createdAtSCM struct {
	claimTargetSCM
	createdAt map[int]time.Time
	author    map[int]string
}

func (f *createdAtSCM) FetchPullRequests(ctx context.Context, refs []ports.SCMPRRef) ([]ports.SCMObservation, error) {
	batch, err := f.claimTargetSCM.FetchPullRequests(ctx, refs)
	batch[0].PR.CreatedAtProvider = f.createdAt[refs[0].Number]
	batch[0].PR.Author = f.author[refs[0].Number]
	return batch, err
}

// The PRs a session opened are attached in one pass, whatever branch they are
// on and beside the PR it already had. A PR another active session owns stays
// with that session, a PR older than the session, authored by another account
// or in another repository is refused, and the session's recorded branch is
// left alone.
func TestClaimCreatedPRsAttachesEachWithoutTakingOver(t *testing.T) {
	st := sqlitetest.MustOpen(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	newWorker := func(branch string) domain.SessionID {
		t.Helper()
		rec, err := st.CreateSession(ctx, domain.SessionRecord{
			ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
			Metadata:  domain.SessionMetadata{Branch: branch, WorkspacePath: "/ws"},
			CreatedAt: now, UpdatedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		return rec.ID
	}
	pr := func(number int) string { return fmt.Sprintf("https://github.com/acme/repo/pull/%d", number) }
	owned := func(id domain.SessionID) []string {
		t.Helper()
		prs, err := st.ListPRsBySession(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		var urls []string
		for _, pr := range prs {
			urls = append(urls, pr.URL)
		}
		slices.Sort(urls)
		return urls
	}
	worker, other := newWorker("orchestrator/mer-1/root"), newWorker("orchestrator/mer-2/root")
	for number, owner := range map[int]domain.SessionID{1: worker, 4: other} {
		if err := st.WriteSCMObservation(ctx, domain.PullRequest{URL: pr(number), SessionID: owner, Number: number, UpdatedAt: now, ObservedAt: now}, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
			t.Fatal(err)
		}
	}

	scm := &createdAtSCM{
		createdAt: map[int]time.Time{2: now.Add(time.Minute), 5: now.Add(-time.Hour)},
		author:    map[int]string{2: "Operator", 6: "someone-else"},
	}
	svc := NewWithDeps(Deps{Store: st, SCM: scm, GithubIdentity: &signedIn{identity: ports.SCMIdentity{Login: "operator", Human: true}}})
	svc.runBackground = runInline
	// perf/* branches are outside the session namespace, so only the command's
	// own output ties these PRs to the session.
	if err := svc.ClaimCreatedPRs(ctx, worker, []string{pr(2), pr(3), pr(5), pr(6), pr(1), "https://github.com/other/repo/pull/9", pr(4)}); err != nil {
		t.Fatal(err)
	}
	if claims, err := st.ListCreatedPRClaims(ctx); err != nil || len(claims) != 0 {
		t.Fatalf("definitive claims left pending: %v %v", claims, err)
	}

	if got, want := owned(worker), []string{pr(1), pr(2), pr(3)}; !slices.Equal(got, want) {
		t.Fatalf("worker PRs = %v, want %v", got, want)
	}
	if got, want := owned(other), []string{pr(4)}; !slices.Equal(got, want) {
		t.Fatalf("other session's PRs = %v, want %v: an active owner's PR was taken", got, want)
	}
	if len(scm.refs) != 1 || scm.refs[0].URL != pr(4) {
		t.Fatalf("last provider read = %+v, want the refused %s: an owned or foreign PR must not be fetched", scm.refs, pr(4))
	}
	rec, _, err := st.GetSession(ctx, worker)
	if err != nil || rec.Metadata.Branch != "orchestrator/mer-1/root" {
		t.Fatalf("session branch = %q, err=%v, want it unchanged", rec.Metadata.Branch, err)
	}
}

func TestCreatedPRClaimWaitsForMatchingObservation(t *testing.T) {
	ctx := context.Background()
	st := sqlitetest.MustOpen(t)
	now := time.Now().UTC().Truncate(time.Second)
	if err := st.UpsertProject(ctx, domain.ProjectRecord{ID: "p", Path: t.TempDir(), RepoOriginURL: "https://github.com/acme/repo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	rec, err := st.CreateSession(ctx, domain.SessionRecord{ProjectID: "p", Kind: domain.KindWorker, Harness: domain.HarnessFake, Metadata: domain.SessionMetadata{WorkspacePath: t.TempDir()}, CreatedAt: now, UpdatedAt: now})
	if err != nil {
		t.Fatal(err)
	}
	const url = "https://github.com/acme/repo/pull/42"
	scm := &fakeSCM{}
	svc := NewWithDeps(Deps{Store: st, SCM: scm})
	svc.SetGitHubRepositoryResolver(&fakeGitHubRepos{repos: map[string]ports.GitHubRepository{
		"acme/repo":    {ID: 1},
		"acme/other":   {ID: 2},
		"acme/renamed": {ID: 1},
	}})
	svc.runBackground = func(func()) {} // Leave the receipt for the recovery sweep.
	if err := svc.ClaimCreatedPRs(ctx, rec.ID, []string{url}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		provider, host, repo, url string
		number                    int
		closed                    bool
	}{
		{"gitlab", "github.com", "acme/repo", url, 42, false},
		{"github", "other.example", "acme/repo", url, 42, false},
		{"github", "github.com", "acme/other", url, 42, false},
		{"", "github.com", "acme/repo", url, 42, false},
		{"github", "", "acme/repo", url, 42, true},
		{"github", "github.com", "", url, 42, false},
		{"github", "github.com", "acme/repo", "", 42, false},
		{"github", "github.com", "acme/repo", url, 0, false},
		{"github", "github.com", "acme/repo", url, 43, false},
		{"github", "github.com", "acme/repo", "https://github.com/acme/repo/pull/43", 42, false},
		{"github", "github.com", "acme/other", "https://github.com/acme/other/pull/42", 42, false},
	} {
		scm.obs = ports.SCMObservation{Fetched: true, Provider: tc.provider, Host: tc.host, Repo: tc.repo,
			PR: ports.SCMPRObservation{Number: tc.number, URL: tc.url, Closed: tc.closed}}
		if err := svc.RecoverCreatedPRClaims(ctx); err != nil {
			t.Fatal(err)
		}
		if owned, err := st.ListPRsBySession(ctx, rec.ID); err != nil || len(owned) != 0 {
			t.Fatalf("mismatched observation claimed: %+v, err=%v", owned, err)
		}
		if _, err := svc.ClaimPR(ctx, rec.ID, url, ClaimPROptions{}); !errors.Is(err, ErrSCMUnavailable) {
			t.Fatalf("manual claim with %+v: got %v, want unavailable", tc, err)
		}
		if pending, err := st.ListCreatedPRClaims(ctx); err != nil || len(pending) != 1 || pending[0].URL != url {
			t.Fatalf("receipt lost: %v, err=%v", pending, err)
		}
	}
	// A verified repository rename still identifies the original PR.
	const renamed = "https://github.com/acme/renamed/pull/42"
	scm.obs = ports.SCMObservation{Fetched: true, Provider: "github", Host: "github.com", Repo: "acme/renamed",
		PR: ports.SCMPRObservation{Number: 42, URL: renamed}}
	if err := svc.RecoverCreatedPRClaims(ctx); err != nil {
		t.Fatal(err)
	}
	if owned, err := st.ListPRsBySession(ctx, rec.ID); err != nil || len(owned) != 1 || owned[0].URL != renamed {
		t.Fatalf("matching observation: %v, err=%v", owned, err)
	}
	if pending, err := st.ListCreatedPRClaims(ctx); err != nil || len(pending) != 0 {
		t.Fatalf("receipt not settled: %v, err=%v", pending, err)
	}
}
