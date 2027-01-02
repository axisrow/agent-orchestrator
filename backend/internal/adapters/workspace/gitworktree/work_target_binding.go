package gitworktree

import "github.com/aoagents/agent-orchestrator/backend/internal/worktarget"

// BindLocalChange compares this committed resolver result to a trusted local
// change record. The caller must independently obtain current authorization
// and durable project/session generations; the bind is not dispatch authority.
// No PR URL, provider state, or actual launch is manufactured.
func (t LocalWorkTarget) BindLocalChange(authority worktarget.Authority) (worktarget.PinnedLocalTarget, error) {
	return worktarget.BindLocal(authority, worktarget.Observation{
		Git: worktarget.GitRevision{
			BaseRef: t.BaseRef, BaseSHA: t.BaseSHA, BaseTreeSHA: t.BaseTreeSHA,
			HeadSHA: t.HeadSHA, HeadTreeSHA: t.HeadTreeSHA, MergeBaseSHA: t.MergeBaseSHA,
			HeadBranch: t.HeadBranch, PatchSHA256: t.PatchSHA256,
		},
		RepositoryRoot: t.RepositoryRoot, WorktreeRoot: t.WorktreeRoot,
		GitCommonDir: t.GitCommonDir, Patch: t.Patch,
	})
}
