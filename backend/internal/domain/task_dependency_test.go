package domain

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/pkg/contract"
)

// A task with an open dependency does not start (#512). An open PR, a green
// check and a worker gone idle are not its criterion; a merged PR is.
func TestStartUnlessHeldKeepsTaskWithOpenDependency(t *testing.T) {
	prA := PRFacts{CI: contract.CIPassing, Mergeability: contract.MergeMergeable}
	confirmed := func(taskID string, criterion TaskCriterion) bool {
		return taskID == "A" && criterion == CriterionPRMerged && prA.Merged
	}
	starts := 0
	start := func() { starts++ }
	dependsOnA := []TaskDependency{{TaskID: "A", Requires: CriterionPRMerged}}

	for range 3 {
		hold, started := StartUnlessHeld(dependsOnA, confirmed, start)
		if started || hold != dependsOnA[0] {
			t.Fatalf("started = %v, hold = %+v, want B held on %+v while A's PR is open", started, hold, dependsOnA[0])
		}
	}
	if starts != 0 {
		t.Fatalf("B started %d times while A's PR was open", starts)
	}

	prA.Merged = true
	if _, started := StartUnlessHeld(dependsOnA, confirmed, start); !started || starts != 1 {
		t.Fatalf("started = %v after %d starts, want B started once A's PR merged", started, starts)
	}
}
