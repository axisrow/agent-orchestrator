package gitworktree

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/worktarget"
)

func TestBindRealLocalGitTargetToReviewAndQA(t *testing.T) {
	f := makeLocalTargetFixture(t)
	target, err := ResolveLocalWorkTarget(context.Background(), f.git, f.request())
	if err != nil {
		t.Fatal(err)
	}
	// Synthetic trusted authority fixture. No actual project, user, workflow
	// registration or report authority is created by the target resolver.
	authority := worktarget.Authority{
		Identity: worktarget.Identity{
			Kind: worktarget.LocalGit, ChangeID: "local-change-1", ChangeRevision: 1,
			Scope: worktarget.Scope{
				OwnerID: "owner-fixture", ProjectID: "project-fixture", RepositoryID: "repo-fixture",
				HostID: "host-fixture", ImplementationSessionID: "session-fixture", RepositoryRevision: 1,
			},
			Git: worktarget.GitRevision{
				BaseRef: target.BaseRef, BaseSHA: target.BaseSHA, BaseTreeSHA: target.BaseTreeSHA,
				HeadSHA: target.HeadSHA, HeadTreeSHA: target.HeadTreeSHA, MergeBaseSHA: target.MergeBaseSHA,
				HeadBranch: target.HeadBranch, PatchSHA256: target.PatchSHA256,
			},
			WorkflowRevision: 1, WorkflowHash: "sha256:" + strings.Repeat("a", 64), RegistryRevision: 1,
		},
		RepositoryRoot: target.RepositoryRoot, WorktreeRoot: target.WorktreeRoot, GitCommonDir: target.GitCommonDir,
	}
	pinned, err := target.BindLocalChange(authority)
	if err != nil {
		t.Fatal(err)
	}
	review, err := pinned.ReviewInput()
	if err != nil || review.Diff != target.Patch || review.HeadSHA != f.head || review.BaseSHA != f.base {
		t.Fatalf("real Git target not mapped into standalone comparison: %v", err)
	}
	qa, err := pinned.QACheckoutInput()
	if err != nil || qa.Identity != review.Identity || qa.CheckoutSHA != f.head || qa.CheckoutTree != target.HeadTreeSHA {
		t.Fatalf("real Git target not mapped into QA checkout evidence: %v", err)
	}
	target.Patch += "+not part of the observed commit\n"
	if _, err := target.BindLocalChange(authority); !errors.Is(err, worktarget.ErrLocalTargetBinding) {
		t.Fatalf("tampered local patch admitted: %v", err)
	}
}
