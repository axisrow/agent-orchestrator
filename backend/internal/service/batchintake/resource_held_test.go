package batchintake

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestResourceHeldDoesNotTrustNominalIdentity(t *testing.T) {
	// Even a different named provider, account, repository and worktree
	// cannot establish spare capacity or actual independent effects.
	for _, tc := range []struct {
		name string
		next *domain.BatchIntakePlanFacts
	}{
		{"missing-plan", nil},
		{"same-nominal-resource", &domain.BatchIntakePlanFacts{Repository: "owner/repo", Worktree: "held", Provider: "codex", Account: "A"}},
		{"different-nominal-worktree", &domain.BatchIntakePlanFacts{Repository: "owner/repo", Worktree: "next", Provider: "codex", Account: "A"}},
		{"different-nominal-account", &domain.BatchIntakePlanFacts{Repository: "owner/repo", Worktree: "next", Provider: "codex", Account: "B"}},
		{"different-nominal-provider", &domain.BatchIntakePlanFacts{Repository: "other/repo", Worktree: "next", Provider: "copilot", Account: "B"}},
		{"unknown-outcome", &domain.BatchIntakePlanFacts{UnknownOutcome: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !resourceHeld(tc.next, []reservation{{}}) {
				t.Fatal("live claim released based on nominal labels")
			}
		})
	}
	if resourceHeld(nil, nil) {
		t.Fatal("idle queue must accept legacy planless work")
	}
	if !resourceHeld(&domain.BatchIntakePlanFacts{UnknownOutcome: true}, nil) {
		t.Fatal("unknown outcome admitted on idle queue")
	}
}

func TestPredispatchReceiptOnlyExactUnstartedClaim(t *testing.T) {
	id := domain.SessionID("already-linked")
	for _, tc := range []struct {
		name string
		item domain.BatchIntakeItem
		want bool
	}{
		{"first attempt", domain.BatchIntakeItem{AttemptCount: 1}, true},
		{"routing receipt", domain.BatchIntakeItem{AttemptCount: 2, ErrorMessage: predispatchRouteReceipt}, true},
		{"dependency receipt", domain.BatchIntakeItem{AttemptCount: 3, ErrorMessage: predispatchDependencyReceipt}, true},
		{"unconfirmed spawn", domain.BatchIntakeItem{AttemptCount: 2, ErrorMessage: "spawn unconfirmed, pending retry"}, false},
		{"lookalike receipt", domain.BatchIntakeItem{AttemptCount: 2, ErrorMessage: "fake " + predispatchRouteReceipt}, false},
		{"not a claim", domain.BatchIntakeItem{ErrorMessage: predispatchRouteReceipt}, false},
		{"linked first attempt", domain.BatchIntakeItem{AttemptCount: 1, SessionID: &id}, false},
		{"linked receipt", domain.BatchIntakeItem{AttemptCount: 2, SessionID: &id, ErrorMessage: predispatchRouteReceipt}, false},
		{"unknown first attempt", domain.BatchIntakeItem{AttemptCount: 1, Plan: &domain.BatchIntakePlanFacts{UnknownOutcome: true}}, false},
		{"unknown receipt", domain.BatchIntakeItem{AttemptCount: 2, ErrorMessage: predispatchDependencyReceipt, Plan: &domain.BatchIntakePlanFacts{UnknownOutcome: true}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := predispatchUnstarted(tc.item); got != tc.want {
				t.Fatalf("got %v want %v", got, tc.want)
			}
		})
	}
}

// 20 candidates: 18 distinct nominal labels, one held live claim, one
// dependency. No actual slot/resource receipt means none of the 18 can
// dispatch around the live claim. The serial pending-only case is covered
// by TestBatchIntakePendingOnlyHoldsAllowEighteen in the store fixture.
func TestTwentyNominalCandidatesDoNotFreeLiveSlot(t *testing.T) {
	held := []reservation{{}}
	for i := 0; i < 18; i++ {
		if !resourceHeld(&domain.BatchIntakePlanFacts{Repository: "owner/repo", Worktree: string(rune('A' + i)), Provider: "codex", Account: "A"}, held) {
			t.Fatal("unverified independent candidate admitted")
		}
	}
}
