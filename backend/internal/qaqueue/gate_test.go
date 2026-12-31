package qaqueue

import (
	"maps"
	"slices"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func dependencies(task synthTask) []domain.TaskDependency {
	deps := make([]domain.TaskDependency, 0, len(task.Requires))
	for _, id := range task.Requires {
		deps = append(deps, domain.TaskDependency{TaskID: id, Requires: domain.CriterionPRMerged})
	}
	return deps
}

func runGate(tasks []synthTask, confirmed func(string, domain.TaskCriterion) bool) (started []string, held map[string]domain.TaskDependency) {
	held = map[string]domain.TaskDependency{}
	for _, task := range tasks {
		hold, ok := domain.StartUnlessHeld(dependencies(task), confirmed, func() { started = append(started, task.ID) })
		if !ok {
			held[task.ID] = hold
		}
	}
	return started, held
}

func mergedWhere(match func(synthTask) bool) func(string, domain.TaskCriterion) bool {
	known := map[string]synthTask{}
	for _, task := range synthTasks() {
		known[task.ID] = task
	}
	return func(id string, criterion domain.TaskCriterion) bool {
		task, ok := known[id]
		return ok && criterion == domain.CriterionPRMerged && match(task)
	}
}

func byOS(ids []string) map[string]int {
	osOf := map[string]string{}
	for _, task := range synthTasks() {
		osOf[task.ID] = task.OS
	}
	counts := map[string]int{}
	for _, id := range ids {
		counts[osOf[id]]++
	}
	return counts
}

func TestNothingConfirmedStartsRootsOnlyAndAccountsForEveryTask(t *testing.T) {
	started, held := runGate(synthTasks(), func(string, domain.TaskCriterion) bool { return false })
	if len(started) != 50 || len(held) != 100 {
		t.Fatalf("started=%d held=%d, want 50 and 100", len(started), len(held))
	}
	if want := map[string]int{"linux": 17, "macos": 17, "windows": 16}; !maps.Equal(byOS(started), want) {
		t.Fatalf("started by OS %v, want %v", byOS(started), want)
	}
	var heldIDs []string
	for id := range held {
		heldIDs = append(heldIDs, id)
	}
	if want := map[string]int{"linux": 34, "macos": 34, "windows": 32}; !maps.Equal(byOS(heldIDs), want) {
		t.Fatalf("held by OS %v, want %v", byOS(heldIDs), want)
	}
	for _, task := range synthTasks() {
		hold, isHeld := held[task.ID]
		if isHeld == (len(task.Requires) == 0) {
			t.Fatalf("%s: held=%v with %d dependencies", task.ID, isHeld, len(task.Requires))
		}
		if isHeld && hold.TaskID != task.Requires[0] {
			t.Fatalf("%s: reported hold %q, want first dependency %q", task.ID, hold.TaskID, task.Requires[0])
		}
	}
}

func TestAllMergedStartsEveryTaskExactlyOnce(t *testing.T) {
	started, held := runGate(synthTasks(), func(string, domain.TaskCriterion) bool { return true })
	if want := map[string]int{"linux": 51, "macos": 51, "windows": 48}; !maps.Equal(byOS(started), want) {
		t.Fatalf("started by OS %v, want %v", byOS(started), want)
	}
	if len(held) != 0 || len(started) != 150 || len(slices.Compact(slices.Sorted(slices.Values(started)))) != 150 {
		t.Fatalf("started=%d held=%d, want 150 unique starts and no hold", len(started), len(held))
	}
}

func TestRootsOnlyMergedHoldsJoinsOnTheirSinglePredecessor(t *testing.T) {
	first, held := runGate(synthTasks(), mergedWhere(func(task synthTask) bool { return len(task.Requires) == 0 }))
	if len(first) != 100 || len(held) != 50 {
		t.Fatalf("first pass started=%d held=%d, want 100 and 50", len(first), len(held))
	}
	if want := map[string]int{"linux": 34, "macos": 34, "windows": 32}; !maps.Equal(byOS(first), want) {
		t.Fatalf("first pass by OS %v, want %v", byOS(first), want)
	}
	var joins []synthTask
	for _, task := range synthTasks() {
		hold, ok := held[task.ID]
		if !ok {
			continue
		}
		joins = append(joins, task)
		if len(task.Requires) != 2 || hold.TaskID != task.Requires[0] {
			t.Fatalf("%s: hold %+v", task.ID, hold)
		}
	}
	second, stillHeld := runGate(joins, mergedWhere(func(task synthTask) bool { return len(task.Requires) <= 1 }))
	if want := map[string]int{"linux": 17, "macos": 17, "windows": 16}; !maps.Equal(byOS(second), want) {
		t.Fatalf("second pass by OS %v, want %v", byOS(second), want)
	}
	if len(stillHeld) != 0 || len(second) != 50 {
		t.Fatalf("second pass started=%d held=%d, want 50 and 0", len(second), len(stillHeld))
	}
}

func TestRepeatedDependencyStartsOnceAndHoldsOnTheFirstOpenOne(t *testing.T) {
	var noisy []synthTask
	for _, task := range synthTasks() {
		if len(task.Requires) == 2 {
			task.Requires = slices.Concat(task.Requires, task.Requires, task.Requires)
			noisy = append(noisy, task)
		}
	}
	started, held := runGate(noisy, func(string, domain.TaskCriterion) bool { return false })
	if len(started) != 0 || len(held) != 50 {
		t.Fatalf("nothing merged: started=%d held=%d, want 0 and 50", len(started), len(held))
	}
	for _, task := range noisy {
		if len(task.Requires) != 6 || held[task.ID].TaskID != task.Requires[0] {
			t.Fatalf("%s: hold %+v", task.ID, held[task.ID])
		}
	}
	started, held = runGate(noisy, func(string, domain.TaskCriterion) bool { return true })
	if len(held) != 0 || len(started) != 50 || len(slices.Compact(slices.Sorted(slices.Values(started)))) != 50 {
		t.Fatalf("all merged: started=%d held=%d, want 50 unique starts and no hold", len(started), len(held))
	}
}
