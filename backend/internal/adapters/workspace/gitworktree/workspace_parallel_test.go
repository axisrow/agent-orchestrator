package gitworktree

import (
	"context"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestWorkspaceIntegrationChildBaseProbesOverlapWithSharedBudget(t *testing.T) {
	git := requireGit(t)
	tmp := t.TempDir()
	root := setupOriginClone(t, git, filepath.Join(tmp, "root"))
	api := setupOriginClone(t, git, filepath.Join(tmp, "api"))
	web := setupOriginClone(t, git, filepath.Join(tmp, "web"))
	ws, err := New(Options{Binary: git, ManagedRoot: filepath.Join(tmp, "managed"), RepoResolver: StaticRepoResolver{"proj": root}})
	if err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	var arrived atomic.Int32
	deadlines := make(chan time.Time, 2)
	run := ws.run
	ws.run = func(ctx context.Context, binary string, args ...string) ([]byte, error) {
		if len(args) > 2 && args[2] == "ls-remote" && (args[1] == api || args[1] == web) {
			deadline, ok := ctx.Deadline()
			if !ok {
				t.Error("child remote probe did not receive the shared deadline")
			}
			deadlines <- deadline
			if arrived.Add(1) == 2 {
				close(gate)
			}
			select {
			case <-gate:
			case <-ctx.Done():
				t.Error("other child did not reach discovery before the deadline")
				return nil, ctx.Err()
			}
		}
		return run(ctx, binary, args...)
	}
	ctx := context.Background()
	info, err := ws.CreateWorkspaceProject(ctx, ports.WorkspaceProjectConfig{
		ProjectID: "proj", SessionID: "parallel", Kind: domain.KindWorker,
		Branch: "ao/parallel", RootRepoPath: root, BaseBranch: "main",
		Repos: []ports.WorkspaceProjectRepoConfig{
			{Name: "api", RelativePath: "services/api", RepoPath: api},
			{Name: "web", RelativePath: "services/web", RepoPath: web},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := ws.DestroyWorkspaceProject(ctx, info); err != nil {
			t.Error(err)
		}
	})
	if got := arrived.Load(); got != 2 {
		t.Fatalf("remote probes = %d, want 2", got)
	}
	if left, right := <-deadlines, <-deadlines; !left.Equal(right) {
		t.Fatalf("different remote budgets: %v vs %v", left, right)
	}
	if n := len(info.Worktrees); n != 3 || info.Worktrees[1].RepoName != "api" || info.Worktrees[2].RepoName != "web" {
		t.Fatalf("worktrees not returned in project order: %+v", info.Worktrees)
	}
}

func TestWorkspaceIntegrationChildBaseFailureDoesNotCreateWorktrees(t *testing.T) {
	git := requireGit(t)
	tmp := t.TempDir()
	root := setupOriginClone(t, git, filepath.Join(tmp, "root"))
	api := setupOriginClone(t, git, filepath.Join(tmp, "api"))
	web := setupOriginClone(t, git, filepath.Join(tmp, "web"))
	ws, err := New(Options{Binary: git, ManagedRoot: filepath.Join(tmp, "managed"), RepoResolver: StaticRepoResolver{"proj": root}})
	if err != nil {
		t.Fatal(err)
	}
	info, err := ws.CreateWorkspaceProject(context.Background(), ports.WorkspaceProjectConfig{
		ProjectID: "proj", SessionID: "unresolved", Kind: domain.KindWorker,
		Branch: "ao/unresolved", FreshBranch: true, RootRepoPath: root, BaseBranch: "main",
		Repos: []ports.WorkspaceProjectRepoConfig{
			{Name: "api", RelativePath: "api", RepoPath: api, BaseBranch: "main"},
			{Name: "web", RelativePath: "web", RepoPath: web, BaseBranch: "definitely-missing"},
		},
	})
	if err == nil || !strings.Contains(err.Error(), `workspace repo "web" base`) {
		t.Fatalf("unresolved child: worktrees=%+v err=%v", info.Worktrees, err)
	}
	for _, repo := range []string{root, api, web} {
		if list := gitOutput(t, git, repo, "worktree", "list", "--porcelain"); strings.Contains(list, "unresolved") {
			t.Errorf("worktree left behind in %s:\n%s", repo, list)
		}
		if branches := gitOutput(t, git, repo, "branch", "--list", "ao/unresolved"); branches != "" {
			t.Errorf("session branch left behind in %s: %s", repo, branches)
		}
	}
}

func TestWorkspaceIntegrationSharedGitStoreDisablesParallelChildResolution(t *testing.T) {
	git := requireGit(t)
	tmp := t.TempDir()
	repo := setupOriginClone(t, git, filepath.Join(tmp, "repo"))
	linked := filepath.Join(tmp, "linked")
	runGit(t, git, repo, "worktree", "add", "--detach", linked, "HEAD")
	ws, err := New(Options{Binary: git, ManagedRoot: filepath.Join(tmp, "managed"), RepoResolver: StaticRepoResolver{"proj": repo}})
	if err != nil {
		t.Fatal(err)
	}
	if ws.workspaceProjectDistinctChildStores(context.Background(), []workspaceProjectRepo{{repoPath: repo}, {repoPath: linked}}) {
		t.Fatal("parallel discovery enabled for linked worktrees that share one Git store")
	}
}
