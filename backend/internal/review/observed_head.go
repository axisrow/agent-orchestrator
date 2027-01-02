package review

import (
	"encoding/hex"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// ValidImmutableHead checks a canonical raw Git object ID, not provider
// freshness, checkout availability, or permission to launch work.
func ValidImmutableHead(sha string) bool {
	if (len(sha) != 40 && len(sha) != 64) || strings.ToLower(sha) != sha {
		return false
	}
	decoded, err := hex.DecodeString(sha)
	if err != nil {
		return false
	}
	for _, b := range decoded {
		if b != 0 {
			return true
		}
	}
	return false
}

// ObservedHeadEligible requires a known open, non-draft, non-conflicting PR
// identity and canonical immutable head. Blocked or unstable may be caused
// by pending review or failing CI; neither proves a merge conflict.
// This is eligibility on observed facts only, not live provider freshness.
func ObservedHeadEligible(pr domain.PullRequest) bool {
	if pr.Number <= 0 || pr.URL == "" || strings.TrimSpace(pr.URL) != pr.URL || !ValidImmutableHead(pr.HeadSHA) ||
		pr.Draft || pr.Closed || pr.Merged {
		return false
	}
	switch pr.Mergeability {
	case domain.MergeMergeable, domain.MergeBlocked, domain.MergeUnstable:
		return true
	default:
		return false
	}
}

// ObservedTarget locates precisely one observed PR URL owned by this worker.
// Multiple rows are ambiguous even when they repeat the same head, and an
// eligible row cannot erase a contradictory row.
func ObservedTarget(prs []domain.PullRequest, worker domain.SessionID, url string) (domain.PullRequest, bool) {
	if worker == "" || url == "" {
		return domain.PullRequest{}, false
	}
	var found domain.PullRequest
	count := 0
	for _, pr := range prs {
		if pr.URL != url {
			continue
		}
		found = pr
		count++
	}
	if count != 1 || found.SessionID != worker || !ObservedHeadEligible(found) {
		return domain.PullRequest{}, false
	}
	return found, true
}
