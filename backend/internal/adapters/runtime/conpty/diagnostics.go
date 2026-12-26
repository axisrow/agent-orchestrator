package conpty

import (
	"context"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/procmem"
)

// VerifiedTrees joins the current instance's registry to the usage snapshot.
// A reused PID or a plausible command alone cannot identify a launch.
func VerifiedTrees(ctx context.Context, table *procmem.Table) ([]domain.OrphanMemory, error) {
	entries, complete, err := ptyregistry.Read(ctx)
	if err != nil {
		return nil, err
	}
	if !complete {
		return nil, ptyregistry.ErrRegistryMalformed
	}
	return verifiedTrees(entries, table), nil
}

func verifiedTrees(entries []ptyregistry.Entry, table *procmem.Table) []domain.OrphanMemory {
	var trees []domain.OrphanMemory
	seen := map[int]bool{}
	for _, e := range entries {
		if e.PtyHostPID <= 1 || seen[e.PtyHostPID] || e.PipePath == ptyregistry.UnresolvedPipePath || e.LaunchID == "" || !validSessionID.MatchString(e.SessionID) {
			continue
		}
		tree := table.Tree(e.PtyHostPID)
		if len(tree.Processes) < 2 {
			continue
		}
		root := tree.Processes[0]
		exe, tail, ok := strings.Cut(root.Command, " pty-host ")
		if !ok || exe == "" {
			continue
		}
		_, args := splitHostOptionArgs(strings.Fields(tail))
		if len(args) < 3 || args[0] != e.SessionID {
			continue
		}
		// The direct supervisor carries the generation even when a long cwd
		// truncates the PTY's own argv. Never search arbitrary descendant args.
		prefix := exe + " agent-process supervise --session " + e.SessionID + " "
		for _, p := range tree.Processes[1:] {
			if p.PPID != root.PID || !strings.HasPrefix(p.Command, prefix) {
				continue
			}
			flags := strings.Fields(strings.TrimPrefix(p.Command, prefix))
			if len(flags) >= 2 && flags[0] == "--activity-review" {
				flags = flags[2:]
			}
			if len(flags) < 4 || flags[0] != "--launch" || flags[1] != e.LaunchID || flags[2] != "--" {
				continue
			}
			seen[root.PID] = true
			trees = append(trees, domain.OrphanMemory{ID: e.SessionID, RootPID: root.PID, RSSBytes: tree.RSSBytes})
			break
		}
	}
	return trees
}
