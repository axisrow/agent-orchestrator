package batchintake

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func pendingItem(id, provider string) domain.BatchIntakeItem {
	return domain.BatchIntakeItem{
		ID: domain.BatchIntakeItemID(id), Status: domain.BatchIntakePending,
		Plan: &domain.BatchIntakePlanFacts{Provider: provider, Account: "test"},
	}
}

func TestPreviewAdmissionDeadlineBeforeCoordination(t *testing.T) {
	s := &Service{}
	now := time.Unix(1000, 0)
	var items []domain.BatchIntakeItem
	for i := range 19 {
		row := pendingItem(fmt.Sprintf("coord-%02d", i), "glm")
		row.ProjectID = "coordination"
		row.CreatedAt = now.Add(-time.Hour)
		items = append(items, row)
	}
	qa := pendingItem("qa", "glm")
	qa.ProjectID = "independent"
	qa.CreatedAt = now
	items = append(items, qa)
	timing := map[domain.BatchIntakeItemID]BatchTiming{
		qa.ID: {Deadline: now.Add(time.Hour), Remaining: 45 * time.Minute, Buffer: 10 * time.Minute},
	}
	key := BatchResource{"glm", "test"}
	slots := map[BatchResource]int{key: 10}
	want := []BatchAdmission{{ID: qa.ID, LatestStart: now.Add(5 * time.Minute), Admitted: true}}
	for _, item := range items[:9] {
		want = append(want, BatchAdmission{ID: item.ID, Admitted: true})
	}
	for range 2 {
		before := slices.Clone(items)
		got := s.PreviewAdmission(items, timing, slots)
		if !slices.Equal(got, want) {
			t.Fatalf("admission = %+v, want %+v", got, want)
		}
		if !slices.Equal(before, items) || slots[key] != 10 {
			t.Fatal("preview mutated queue or capacity")
		}
		slices.Reverse(items)
	}
}

func TestPreviewAdmissionProtectsOnlyContestedSlot(t *testing.T) {
	s := &Service{hostID: "local"}
	deadline := time.Unix(2000, 0)
	coord := pendingItem("coord", "glm")
	qa := pendingItem("qa", "glm")
	qa.Plan.Needs = []domain.TaskDependency{{TaskID: "missing-access", Requires: domain.CriterionPRMerged}}
	other := pendingItem("other", "local")
	timing := map[domain.BatchIntakeItemID]BatchTiming{
		qa.ID: {Deadline: deadline}, other.ID: {Deadline: deadline.Add(time.Hour)},
	}
	for _, n := range []int{0, 1, 2} {
		slots := map[BatchResource]int{{"glm", "test"}: n, {"local", "test"}: 1}
		got := s.PreviewAdmission([]domain.BatchIntakeItem{coord, qa, other}, timing, slots)
		want := []BatchAdmission{
			{ID: qa.ID, LatestStart: deadline, Reserved: n > 0},
			{ID: other.ID, LatestStart: deadline.Add(time.Hour), Admitted: true},
		}
		if n == 2 {
			want = append(want, BatchAdmission{ID: coord.ID, Admitted: true})
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%d free slots: got %+v, want %+v", n, got, want)
		}
	}
}

func TestPreviewAdmissionRankingAndEligibility(t *testing.T) {
	s := &Service{hostID: "local"}
	deadline := time.Unix(5000, 0)
	a, b, c := pendingItem("a", "glm"), pendingItem("b", "glm"), pendingItem("c", "glm")
	a.CreatedAt = deadline.Add(-time.Hour)
	b.CreatedAt, c.CreatedAt = deadline.Add(-2*time.Hour), deadline.Add(-3*time.Hour)
	timing := map[domain.BatchIntakeItemID]BatchTiming{
		a.ID: {Deadline: deadline, Priority: 2},
		b.ID: {Deadline: deadline, Priority: 1},
		c.ID: {Deadline: deadline.Add(time.Minute), Remaining: 2 * time.Minute},
	}
	items := []domain.BatchIntakeItem{a, b, c}
	for _, status := range []domain.BatchIntakeStatus{domain.BatchIntakeClaimed, domain.BatchIntakeDone, domain.BatchIntakeFailed} {
		row := pendingItem(string(status), "glm")
		row.Status = status
		items = append(items, row)
	}
	legacy, unknown, remote := pendingItem("legacy", "glm"), pendingItem("unknown", "glm"), pendingItem("remote", "glm")
	legacy.Plan = nil
	unknown.Plan.UnknownOutcome = true
	remote.Plan.AllowedHosts = []string{"remote"}
	items = append(items, legacy, unknown, remote)
	slots := map[BatchResource]int{{"glm", "test"}: 10}
	check := func(want ...domain.BatchIntakeItemID) {
		t.Helper()
		got := s.PreviewAdmission(items, timing, slots)
		if len(got) != len(want) {
			t.Fatalf("got %+v, want %v", got, want)
		}
		for i, id := range want {
			if got[i].ID != id || !got[i].Admitted {
				t.Fatalf("got %+v, want %v", got, want)
			}
		}
	}
	check("c", "a", "b")
	timing[b.ID] = BatchTiming{Deadline: deadline, Priority: 3}
	check("c", "b", "a")
	clear(timing)
	check("c", "b", "a")
}
