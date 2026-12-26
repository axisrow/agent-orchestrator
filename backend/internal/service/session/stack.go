package session

import (
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

// stackInfo is the derived position of one PR within its session's set of PRs.
// PRs form a stack when one targets the source branch of another: PR B is a
// child of PR A when B.TargetBranch == A.SourceBranch and A is open.
type stackInfo struct {
	// Blocked is true when an open PR in the set owns the branch this PR targets,
	// i.e. this PR is a child stacked on a parent that has not merged yet.
	Blocked bool
	// BottomOfStack is true when no open PR sits below this one. It is the only
	// PR in a stack that should receive a merge-conflict rebase nudge; an
	// independent PR (targeting the base branch) is its own bottom.
	BottomOfStack bool
}

// buildStacks derives the stack position of every PR from the source/target
// branch columns alone. A parent counts only while open, matching the rule that
// a merged or closed parent no longer blocks its children.
func buildStacks(prs []domain.PRFacts) map[string]stackInfo {
	positions := contract.BuildStacks(toContractPRFacts(prs, nil))
	out := make(map[string]stackInfo, len(prs))
	for url, position := range positions {
		out[url] = stackInfo{
			Blocked:       position.Blocked,
			BottomOfStack: position.BottomOfStack,
		}
	}
	return out
}

// stackMergeGate identifies an open root blocking an actual child, not
// merely a mergeable PR. Return its URL to disambiguate PR numbers.
func stackMergeGate(prs []domain.PRFacts, runs []domain.CurrentHeadReviewRun) string {
	if len(prs) < 2 {
		return ""
	}
	// Branch names are local to a repository. Partition before BuildStacks
	// so a foreign source cannot hide a root or supply a child. Keep the
	// input order when more than one repository has a gate.
	byRepo := make(map[string][]domain.PRFacts)
	var repos []string
	for _, pr := range prs {
		repo, err := scmRepoForClaim(pr.URL)
		if err != nil {
			continue // Unknown identity cannot prove a dependency.
		}
		key := strings.ToLower(repo.Host + "/" + repo.Repo)
		if _, seen := byRepo[key]; !seen {
			repos = append(repos, key)
		}
		byRepo[key] = append(byRepo[key], pr)
	}
	for _, key := range repos {
		if group := byRepo[key]; len(group) > 1 {
			if gate := repositoryStackMergeGate(group, runs); gate != "" {
				return gate
			}
		}
	}
	return ""
}

func repositoryStackMergeGate(prs []domain.PRFacts, runs []domain.CurrentHeadReviewRun) string {
	stacks := buildStacks(prs)
	for i, parent := range prs {
		if parent.Closed || parent.Merged || parent.SourceBranch == "" || !stacks[parent.URL].BottomOfStack {
			continue
		}
		status := deriveSCMStatus(prs[i:i+1], runs)
		if status != domain.StatusApproved && status != domain.StatusMergeable {
			continue
		}
		for _, child := range prs {
			if child.URL != parent.URL && !child.Merged && !child.Closed && stacks[child.URL].Blocked && child.TargetBranch == parent.SourceBranch {
				return parent.URL
			}
		}
	}
	return ""
}
