package review

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	reviewcore "github.com/aoagents/agent-orchestrator/backend/internal/review"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
)

type standaloneFixture struct {
	reviewcore.Launcher
	svc          *Service
	destroyed    chan string
	base         atomic.Value
	started      chan reviewcore.LaunchSpec
	proceed      chan struct{}
	calls, posts atomic.Int32
	unconfirmed  atomic.Bool
}

func (f *standaloneFixture) ReviewTarget(_ context.Context, ref ports.SCMPRRef) (ports.SCMPRObservation, error) {
	return ports.SCMPRObservation{URL: ref.URL, Number: ref.Number, HeadSHA: strings.Repeat("a", 40), BaseSHA: f.base.Load().(string)}, nil
}
func (f *standaloneFixture) ReviewPatch(context.Context, ports.SCMPRRef, string, string) (string, error) {
	return "+test", nil
}
func (f *standaloneFixture) Preflight(context.Context, domain.ReviewerHarness, string, ...domain.ReviewerInterfaceMode) error {
	return nil
}
func (f *standaloneFixture) Destroy(_ context.Context, id string) error {
	if f.destroyed != nil {
		f.destroyed <- id
	}
	return nil
}
func (f *standaloneFixture) Spawn(ctx context.Context, spec reviewcore.LaunchSpec) (reviewcore.LaunchResult, error) {
	f.calls.Add(1)
	f.started <- spec
	select {
	case <-ctx.Done():
		return reviewcore.LaunchResult{}, ctx.Err()
	case <-f.proceed:
	}
	result := SubmittedReview{RunID: spec.RunID, Verdict: domain.VerdictApproved, Body: "ok"}
	if _, err := f.svc.SubmitStandalone(ctx, spec.LaunchID, result); err != nil {
		return reviewcore.LaunchResult{}, err
	}
	_, err := f.svc.SubmitStandalone(ctx, spec.LaunchID, result)
	return reviewcore.LaunchResult{HandleID: "review-pr-" + spec.LaunchID}, err
}
func (f *standaloneFixture) PublishReview(context.Context, ports.SCMReviewPublishRequest) (ports.SCMReviewPublishResult, error) {
	f.posts.Add(1)
	return ports.SCMReviewPublishResult{CommentID: "42"}, nil
}
func (f *standaloneFixture) FindPublishedReview(_ context.Context, _ ports.SCMPRRef, lookup ports.SCMReviewPublicationLookup) (ports.SCMReviewPublicationMatch, bool, error) {
	if f.unconfirmed.Load() || !lookup.OwnCommentOnly || !strings.Contains(lookup.Body, lookup.BodyMarker) {
		return ports.SCMReviewPublicationMatch{}, false, nil
	}
	return ports.SCMReviewPublicationMatch{Comment: true, ReviewID: "43"}, true, nil
}

func TestStandaloneAdmissionAndRecovery(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_BASE_URL", agentlaunch.StandaloneGateway)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "fixture")
	ctx := t.Context()
	st, err := sqlite.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f := &standaloneFixture{started: make(chan reviewcore.LaunchSpec, 8), proceed: make(chan struct{})}
	f.base.Store(strings.Repeat("b", 40))
	engine := reviewcore.New(reviewcore.Deps{Launcher: f, CheckStandaloneSandbox: func(context.Context, string) error { return nil }})
	svc := New(engine, st, WithReviewPublisher(f), WithStandalone(ctx, st, f, t.TempDir(), 1))
	f.svc = svc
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
	case spec := <-f.started:
		if spec.RunID != first || spec.WorkerID != "" || spec.ProjectID != "" || spec.Standalone == nil || spec.Standalone.Diff != "+test" {
			t.Fatal("wrong reviewer context")
		}
		for _, tc := range []struct {
			id     string
			result SubmittedReview
		}{
			{"stale", SubmittedReview{RunID: first, Verdict: domain.VerdictApproved, Body: "ok"}},
			{spec.LaunchID, SubmittedReview{RunID: "unrelated", Verdict: domain.VerdictApproved, Body: "ok"}},
			{spec.LaunchID, SubmittedReview{RunID: first, Verdict: domain.VerdictChangesRequested, Body: "missing finding"}},
		} {
			if _, err := svc.SubmitStandalone(ctx, tc.id, tc.result); err == nil {
				t.Fatal("accepted invalid submission")
			}
		}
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
	interrupted.GithubCommentID = ""
	interrupted.GithubCommentURL = ""
	if err := st.SaveStandaloneReview(ctx, interrupted); err != nil {
		t.Fatal(err)
	}
	if wait()[1].Phase != "interrupted" {
		t.Fatal("orphan appears active")
	}
	f.unconfirmed.Store(true)
	if _, err := svc.RequestStandalone(ctx, url); err != nil {
		t.Fatal(err)
	}
	if j := wait()[1]; j.Run.PublishState != domain.ReviewPublishUncertain || j.Phase != "blocked" || j.GithubCommentID != "" || !strings.Contains(j.Problem, "without reposting") || f.posts.Load() != 2 {
		t.Fatalf("ambiguous response must not trigger a new comment: %+v", j)
	}
	f.unconfirmed.Store(false)
	if _, err := svc.RequestStandalone(ctx, url); err != nil {
		t.Fatal(err)
	}
	reconciled := wait()[1]
	if reconciled.GithubCommentID != "43" || reconciled.GithubCommentURL != url+"#issuecomment-43" || reconciled.Run.GithubReviewState != "" || f.posts.Load() != 2 || f.calls.Load() != 3 {
		t.Fatalf("replayed instead of reconciling %+v", reconciled)
	}
}

func TestStandaloneRestartRetiresOnlyRecordedTerminal(t *testing.T) {
	ctx := t.Context()
	st, err := sqlite.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const launchID = "27607acf-3834-40b6-aa7f-bda8f34bd450"
	job := domain.StandaloneReview{
		Phase: "running", LaunchID: launchID, HandleID: "ptyhost-v1:review-pr-" + launchID,
		Run:     domain.ReviewRun{ID: "run-1", PRURL: "https://github.com/o/r/pull/42", TargetSHA: strings.Repeat("a", 40)},
		BaseSHA: strings.Repeat("b", 40),
	}
	if err := st.SaveStandaloneReview(ctx, job); err != nil {
		t.Fatal(err)
	}
	f := &standaloneFixture{destroyed: make(chan string, 2)}
	svc := New(reviewcore.New(reviewcore.Deps{Launcher: f}), st, WithStandalone(ctx, st, f, t.TempDir(), 1))
	if len(f.destroyed) != 1 || <-f.destroyed != job.HandleID {
		t.Fatal("recovery must target only the persisted PTY handle")
	}
	jobs, err := svc.ListStandalone(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].LaunchID != "" || jobs[0].HandleID != "" || jobs[0].Phase != "interrupted" {
		t.Fatalf("bad recovery %+v %v", jobs, err)
	}
	if _, err := svc.SubmitStandalone(ctx, launchID, SubmittedReview{RunID: job.Run.ID, Verdict: domain.VerdictApproved, Body: "stale"}); err == nil {
		t.Fatal("accepted a pre-restart submit")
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
	p := domain.ProjectRecord{ID: "existing", Path: t.TempDir(), Kind: domain.ProjectKindSingleRepo,
		RepoOriginURL: "https://github.com/upstream/repo", RegisteredAt: time.Now().UTC(),
		Config: domain.ProjectConfig{CanonicalRepoURL: "https://github.com/fork/repo", Reviewers: []domain.ReviewerConfig{{
			Harness:     domain.ReviewerClaudeCode,
			AgentConfig: domain.AgentConfig{Model: "sonnet", Effort: "high", Permissions: domain.PermissionModeBypassPermissions, Env: map[string]string{"FIXTURE_SECRET": "never"}, SystemPrompt: "never"},
		}}}}
	if err := st.UpsertProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	before, err := st.ListProjects(ctx)
	if err != nil {
		t.Fatal(err)
	}
	q := standaloneQueue{store: st, dir: dir}
	fork, err := standaloneRef(" HTTPS://GITHUB.COM/Fork/Repo/PULL/42/ ")
	if err != nil || fork.URL != "https://github.com/fork/repo/pull/42" {
		t.Fatalf("canonical URL: %+v %v", fork, err)
	}
	upstream, err := standaloneRef("https://github.com/upstream/repo/pull/42")
	if err != nil {
		t.Fatal(err)
	}
	if cfg, err := q.standaloneSettings(ctx, fork, ""); err != nil || !cfg.IsZero() {
		t.Fatalf("implicitly inherited a project: %v", err)
	}
	file := filepath.Join(dir, "review-defaults.json")
	defaults := domain.ReviewerConfig{Harness: domain.ReviewerClaudeCode, AgentConfig: domain.AgentConfig{Model: "opus", Effort: "medium", Permissions: domain.PermissionModeAuto, Env: map[string]string{"FIXTURE_SECRET": "never"}}}
	data, err := json.Marshal(defaults)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := q.standaloneSettings(ctx, fork, ""); err != nil || !reflect.DeepEqual(cfg, domain.AgentConfig{Model: "opus", Effort: "medium"}) {
		t.Fatalf("defaults: %+v %v", cfg, err)
	}
	if cfg, err := q.standaloneSettings(ctx, fork, p.ID); err != nil || !reflect.DeepEqual(cfg, domain.AgentConfig{Model: "sonnet", Effort: "high"}) {
		t.Fatalf("override: %+v %v", cfg, err)
	}
	for _, tc := range []struct {
		ref     ports.SCMPRRef
		project string
	}{{upstream, p.ID}, {fork, "missing"}} {
		if _, err := q.standaloneSettings(ctx, tc.ref, tc.project); err == nil {
			t.Fatal("accepted nonmatching or missing project")
		}
	}
	if err := os.WriteFile(file, []byte(`{"harness":"claude-code","provider":"direct"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := q.standaloneSettings(ctx, fork, ""); err == nil {
		t.Fatal("accepted provider override")
	}
	if err := os.WriteFile(file, []byte(`{"harness":"claude-code","agentConfig":{"model":"--flag","effort":"high"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := q.standaloneSettings(ctx, fork, ""); err == nil {
		t.Fatal("accepted model flag")
	}
	if after, err := st.ListProjects(ctx); err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("changed registered project")
	}
}

func TestStandalonePersistedSettingsConflictAndLaunch(t *testing.T) {
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())
	t.Setenv("ANTHROPIC_BASE_URL", agentlaunch.StandaloneGateway)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "fixture")
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "low")
	ctx := t.Context()
	dir := t.TempDir()
	st, err := sqlite.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	p := domain.ProjectRecord{ID: "matching", Path: t.TempDir(), Kind: domain.ProjectKindSingleRepo, RepoOriginURL: "https://github.com/o/r", RegisteredAt: time.Now().UTC(),
		Config: domain.ProjectConfig{Reviewers: []domain.ReviewerConfig{{Harness: domain.ReviewerClaudeCode, AgentConfig: domain.AgentConfig{Model: "sonnet", Effort: "high", Env: map[string]string{"FIXTURE_SECRET": "never"}}}}}}
	if err := st.UpsertProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	f := &standaloneFixture{started: make(chan reviewcore.LaunchSpec, 2), proceed: make(chan struct{})}
	f.base.Store(strings.Repeat("b", 40))
	engine := reviewcore.New(reviewcore.Deps{Launcher: f, CheckStandaloneSandbox: func(context.Context, string) error { return nil }})
	svc := New(engine, st, WithReviewPublisher(f), WithStandalone(ctx, st, f, dir, 1))
	f.svc = svc
	defer func() {
		close(f.proceed)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
			svc.standalone.mu.Lock()
			idle := len(svc.standalone.active) == 0
			svc.standalone.mu.Unlock()
			if idle {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	const url = "https://github.com/o/r/pull/42"
	job, err := svc.RequestStandaloneWithProject(ctx, url, p.ID)
	if err != nil || job.Model != "sonnet" || job.Effort != "high" {
		t.Fatalf("job settings: %+v %v", job, err)
	}
	select {
	case spec := <-f.started:
		if spec.ProjectID != "" || spec.WorkerID != "" || spec.AgentConfig.Model != "sonnet" || spec.AgentConfig.Effort != "high" ||
			spec.AgentConfig.Env["CLAUDE_CODE_EFFORT_LEVEL"] != "high" ||
			spec.AgentConfig.Env["FIXTURE_SECRET"] != "" || spec.AgentConfig.Env["ANTHROPIC_BASE_URL"] != agentlaunch.StandaloneGateway {
			t.Fatal("wrong isolated preference launch")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("missing reviewer")
	}
	replay, err := svc.RequestStandaloneWithProject(ctx, url, p.ID)
	if err != nil || replay.Run.ID != job.Run.ID {
		t.Fatalf("same preference replay: %v", err)
	}
	if _, err := svc.RequestStandalone(ctx, url); err == nil {
		t.Fatal("conflicting defaults silently reused review")
	}
	jobs, err := st.ListStandaloneReviews(ctx)
	if err != nil || len(jobs) != 1 || jobs[0].Run.ID != job.Run.ID || jobs[0].Model != "sonnet" || jobs[0].Effort != "high" || f.calls.Load() != 1 {
		t.Fatal("preferences not persisted with exact revision or duplicate launch")
	}
}
