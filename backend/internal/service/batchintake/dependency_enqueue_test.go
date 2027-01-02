package batchintake_test

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestBatchIntakeRejectsMalformedDependencyGraphBeforePersistence(t *testing.T) {
	_, svc, spawner, _ := newTestService(t)
	for _, tc := range []struct {
		name       string
		dependency string
		cycle      bool
	}{
		{"missing", "unknown-task", false},
		{"cycle", "cycle-item-1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := plan(tc.name, 2)
			items[1].Plan = &domain.BatchIntakePlanFacts{Needs: []domain.TaskDependency{{TaskID: tc.dependency, Requires: domain.CriterionPRMerged}}}
			if tc.cycle {
				items[0].Plan = &domain.BatchIntakePlanFacts{Needs: []domain.TaskDependency{{TaskID: string(items[1].ID), Requires: domain.CriterionPRMerged}}}
			}
			if _, err := svc.Enqueue(t.Context(), tc.name, items); err == nil {
				t.Fatal("invalid graph accepted")
			}
			stored, err := svc.Status(t.Context(), tc.name)
			if err != nil || len(stored) != 0 || len(spawner.spawns()) != 0 {
				t.Fatalf("invalid graph persisted or spawned: %v %v", len(stored), err)
			}
		})
	}
}

func TestBatchIntakeReverseOrderStartsPredecessorFirst(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	items := plan("reverse", 2)
	// The dependent sorts first by the original FIFO ID. Only the exact
	// pre-dispatch hold receipt permits skipping it to the ready predecessor.
	items[0].ID = "a-dependent"
	items[0].Plan = &domain.BatchIntakePlanFacts{Needs: []domain.TaskDependency{{TaskID: "z-predecessor", Requires: domain.CriterionPRMerged}}}
	items[1].ID = "z-predecessor"
	if _, err := svc.Enqueue(t.Context(), "reverse", items); err != nil {
		t.Fatal(err)
	}
	waitForLinkedClaim(t, svc, "reverse")
	mustSessionID(t, svc, "reverse", "z-predecessor")
	dependent, found, err := store.GetBatchIntakeItem(t.Context(), items[0].ID)
	if err != nil || !found || dependent.Status != domain.BatchIntakePending || dependent.SessionID != nil ||
		dependent.ErrorMessage != "waiting on unconfirmed dependency (not dispatched)" {
		t.Fatalf("dependency did not hold before dispatch: %+v %v", dependent, err)
	}
	if len(spawner.spawns()) != 1 || spawner.spawns()[0].ClientRequestID != items[1].SpawnClientRequestID {
		t.Fatal("FIFO dependent blocked or bypassed its ready predecessor")
	}
}
