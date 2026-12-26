// Package checkout verifies the working tree of an acceptance session.
package checkout

import (
	"context"
	"fmt"
	"strings"

	aoprocess "github.com/aoagents/agent-orchestrator/backend/internal/process"
)

// Verify checks the QA session's own worktree. Build outputs may be
// untracked, but changes to the code under test invalidate the result.
func Verify(ctx context.Context, path, sha string) error {
	if path == "" || sha == "" {
		return fmt.Errorf("QA checkout or target SHA missing")
	}
	git := func(args ...string) (string, error) {
		cmd := aoprocess.CommandContext(ctx, "git", append([]string{"-C", path}, args...)...)
		out, err := cmd.Output()
		return strings.TrimSpace(string(out)), err
	}
	head, err := git("rev-parse", "--verify", "HEAD")
	if err != nil || head != sha {
		return fmt.Errorf("expected QA HEAD %s, got %q", sha, head)
	}
	if branch, err := git("branch", "--show-current"); err != nil || branch != "" {
		return fmt.Errorf("QA HEAD must be detached at %s", sha)
	}
	if _, err := git("diff", "--quiet", "--no-ext-diff", "HEAD", "--"); err != nil {
		return fmt.Errorf("cannot verify unmodified QA checkout at %s: %w", sha, err)
	}
	return nil
}
