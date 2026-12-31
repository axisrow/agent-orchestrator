package domain

// TaskCriterion is the one outcome that confirms a plan task is finished.
// A green check or an idle worker is not a criterion.
type TaskCriterion string

// CriterionPRMerged is a task's pull request reported merged.
const CriterionPRMerged TaskCriterion = "pr_merged"

// TaskDependency keeps a plan task from starting until another task meets a criterion.
type TaskDependency struct {
	TaskID   string
	Requires TaskCriterion
}

// StartUnlessHeld runs start when every dependency is confirmed and otherwise
// reports the first open one without starting. confirmed says whether a task
// met a criterion; what it does not know is never confirmed.
func StartUnlessHeld(deps []TaskDependency, confirmed func(taskID string, criterion TaskCriterion) bool, start func()) (TaskDependency, bool) {
	for _, dep := range deps {
		if !confirmed(dep.TaskID, dep.Requires) {
			return dep, false
		}
	}
	start()
	return TaskDependency{}, true
}
