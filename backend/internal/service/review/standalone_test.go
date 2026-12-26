package review

import (
	"context"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type standaloneFixture struct {
	base         atomic.Value
	started      chan struct{}
	proceed      chan struct{}
	calls, posts atomic.Int32
}

func (f *standaloneFixture) ReviewTarget(_ context.Context, ref ports.SCMPRRef) (ports.SCMPRObservation, error) {
	return ports.SCMPRObservation{URL: ref.URL, Number: ref.Number, HeadSHA: strings.Repeat("a", 40), BaseSHA: f.base.Load().(string)}, nil
}
func (f *standaloneFixture) ReviewPatch(context.Context, ports.SCMPRRef, string, string) (string, error) {
	return "+test", nil
}
func (f *standaloneFixture) ReviewSnapshot(ctx context.Context, _, _ string, _ domain.AgentConfig) ([]byte, error) {
	f.calls.Add(1)
	f.started <- struct{}{}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-f.proceed:
	}
	return []byte(`{"verdict":"approved","body":"ok"}`), nil
}
func (f *standaloneFixture) PublishReview(context.Context, ports.SCMReviewPublishRequest) (ports.SCMReviewPublishResult, error) {
	f.posts.Add(1)
	return ports.SCMReviewPublishResult{State: "APPROVED", ReviewID: "42"}, nil
}
func (f *standaloneFixture) FindPublishedReview(context.Context, ports.SCMPRRef, ports.SCMReviewPublicationLookup) (ports.SCMReviewPublicationMatch, bool, error) {
	return ports.SCMReviewPublicationMatch{State: "COMMENTED", ReviewID: "43"}, true, nil
}

func TestStandaloneAdmissionAndRecovery(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f := &standaloneFixture{started: make(chan struct{}, 8), proceed: make(chan struct{})}
	f.base.Store(strings.Repeat("b", 40))
	svc := New(reviewcore.New(reviewcore.Deps{}), st, WithReviewPublisher(f), WithStandalone(ctx, st, f, f, t.TempDir(), 1))
	const url = "https://github.com/o/r/pull/42"
	for _, bad := range []string{"42", "https://example.com/o/r/pull/42", "https://github.com/o/../pull/42", url + "?other"} {
		if _, err := svc.RequestStandalone(ctx, bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
	var wg sync.WaitGroup
	ids := make(chan string, 10)
	for range 10 {
		wg.Go(func() {
			j, err := svc.RequestStandalone(ctx, url)
			if err != nil {
				t.Error(err)
				return
			}
			ids <- j.Run.ID
		})
	}
	wg.Wait()
	close(ids)
	first := <-ids
	for id := range ids {
		if id != first {
			t.Fatal("concurrent duplicate")
		}
	}
	select {
	case <-f.started:
	case <-time.After(5 * time.Second):
		t.Fatal("missing reviewer")
	}
	f.base.Store(strings.Repeat("c", 40))
	fresh, err := svc.RequestStandalone(ctx, url)
	if err != nil || fresh.Run.ID == first {
		t.Fatalf("base change reused job: %v", err)
	}
	other, err := svc.RequestStandalone(ctx, "https://github.com/other/r/pull/42")
	if err != nil || other.Run.ID == fresh.Run.ID {
		t.Fatalf("unrelated PR collision: %v", err)
	}
	if f.calls.Load() != 1 {
		t.Fatal("capacity exceeded")
	}
	close(f.proceed)
	wait := func() []domain.StandaloneReview {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			svc.standalone.mu.Lock()
			idle := len(svc.standalone.active) == 0
			svc.standalone.mu.Unlock()
			if idle {
				jobs, err := svc.ListStandalone(ctx)
				if err != nil {
					t.Fatal(err)
				}
				return jobs
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("did not finish")
		return nil
	}
	jobs := wait()
	if len(jobs) != 3 || jobs[2].Phase != "blocked" || !strings.Contains(jobs[2].Problem, "base changed") || f.posts.Load() != 2 || f.calls.Load() != 3 {
		t.Fatalf("stale revision published or lost job: %+v", jobs)
	}
	// Model a daemon exit after the POST but before the acknowledgement.
	interrupted := jobs[1]
	interrupted.Phase = "publishing"
	interrupted.Run.PublishState = domain.ReviewPublishPublishing
	interrupted.Run.GithubReviewID = ""
	interrupted.Run.GithubReviewState = ""
	if err := st.SaveStandaloneReview(ctx, interrupted); err != nil {
		t.Fatal(err)
	}
	if wait()[1].Phase != "interrupted" {
		t.Fatal("orphan appears active")
	}
	if _, err := svc.RequestStandalone(ctx, url); err != nil {
		t.Fatal(err)
	}
	reconciled := wait()[1]
	if reconciled.Run.GithubReviewID != "43" || reconciled.Run.GithubReviewState != "COMMENTED" || f.posts.Load() != 2 || f.calls.Load() != 3 {
		t.Fatalf("replayed instead of reconciling %+v", reconciled)
	}
}

func TestStandaloneExplicitSettings(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	st, err := sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := domain.ProjectRecord{ID: "existing", Path: t.TempDir(), Kind: domain.ProjectKindSingleRepo, RepoOriginURL: "https://github.com/upstream/repo", RegisteredAt: time.Now().UTC(),
		Config: domain.ProjectConfig{CanonicalRepoURL: "https://github.com/fork/repo", Reviewers: []domain.ReviewerConfig{{Harness: domain.ReviewerClaudeCode, AgentConfig: domain.AgentConfig{Model: "sonnet", Permissions: domain.PermissionModeAuto}}}}}
	if err := st.UpsertProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	before, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	q := standaloneQueue{store: st, dir: dir}
	fork, _ := standaloneRef("https://github.com/Fork/Repo/pull/42")
	upstream, _ := standaloneRef("https://github.com/upstream/repo/pull/42")
	if cfg, err := q.standaloneSettings(ctx, fork, ""); err != nil || !cfg.IsZero() {
		t.Fatalf("implicitly inherited a project: %v", err)
	}
	if cfg, err := q.standaloneSettings(ctx, fork, p.ID); err != nil || cfg.Model != "sonnet" || cfg.Permissions != "" {
		t.Fatalf("override: %+v %v", cfg, err)
	}
	if _, err := q.standaloneSettings(ctx, upstream, p.ID); err == nil {
		t.Fatal("origin superseded canonical URL")
	}
	if _, err := q.standaloneSettings(ctx, fork, "missing"); err == nil {
		t.Fatal("accepted missing project")
	}
	if after, err := st.ListProjects(ctx); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("changed registered project")
	}
}
