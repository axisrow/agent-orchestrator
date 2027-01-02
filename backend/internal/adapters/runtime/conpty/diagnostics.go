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
	// Windows proves the process identity, but cannot distinguish two
	// owners claiming that same process. Resolve conflicts before PID
	// deduplication so a live owner's record can never be hidden by order.
	type windowsRoot struct {
		pid     int
		created uint64
	}
	claims := make(map[windowsRoot]ptyregistry.Entry)
	for _, e := range entries {
		if e.CreationFiletime == 0 {
			continue
		}
		key := windowsRoot{e.PtyHostPID, e.CreationFiletime}
		if prev, ok := claims[key]; ok && prev != e {
			claims[key] = ptyregistry.Entry{} // permanently ambiguous
			continue
		}
		claims[key] = e
	}

	var trees []domain.OrphanMemory
	seen := map[int]bool{}
	for _, e := range entries {
		// Standalone shell lifetimes are not worker/reviewer launch IDs.
		// The shell service owns these handles independently of session rows.
		if domain.ValidStandaloneShellHandle(e.SessionID) && domain.ValidStandaloneShellInputGeneration(e.LaunchID) {
			continue
		}
		if e.PtyHostPID <= 1 || seen[e.PtyHostPID] || e.PipePath == ptyregistry.UnresolvedPipePath || e.LaunchID == "" || !validSessionID.MatchString(e.SessionID) {
			continue
		}
		tree := table.Tree(e.PtyHostPID)
		if len(tree.Processes) < 2 {
			continue
		}
		root := tree.Processes[0]
		if e.CreationFiletime != 0 || root.CreationFiletime != 0 {
			if claims[windowsRoot{root.PID, root.CreationFiletime}] != e || !matchesWindowsTree(e, tree.Processes) {
				continue
			}
		} else if !matchesSupervisor(e, tree.Processes) {
			continue
		}
		seen[root.PID] = true
		trees = append(trees, domain.OrphanMemory{ID: e.SessionID, RootPID: root.PID, RSSBytes: tree.RSSBytes})
	}
	return trees
}

// Windows Toolhelp only gives the executable name. Instead match the exact
// creation tick captured while AO held the launched host's process handle.
// A Windows parent PID can outlive its owner and point at a reused PID.
// Tree returns parents before children, so reject any uncertain edge.
func matchesWindowsTree(e ptyregistry.Entry, rows []procmem.Process) bool {
	root := rows[0]
	if e.CreationFiletime == 0 || root.CreationFiletime != e.CreationFiletime {
		return false
	}
	starts := map[int]uint64{root.PID: root.CreationFiletime}
	for _, child := range rows[1:] {
		parent := starts[child.PPID]
		if parent == 0 || child.CreationFiletime < parent {
			return false
		}
		starts[child.PID] = child.CreationFiletime
	}
	return true
}

func matchesSupervisor(e ptyregistry.Entry, rows []procmem.Process) bool {
	root := rows[0]
	exe, tail, ok := strings.Cut(root.Command, " pty-host ")
	if !ok || exe == "" {
		return false
	}
	_, args := splitHostOptionArgs(strings.Fields(tail))
	if len(args) < 3 || args[0] != e.SessionID {
		return false
	}
	// The direct supervisor carries the generation even when a long cwd
	// truncates the PTY's own argv. Never search arbitrary descendant args.
	prefix := exe + " agent-process supervise --session " + e.SessionID + " "
	for _, p := range rows[1:] {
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
		return true
	}
	return false
}
