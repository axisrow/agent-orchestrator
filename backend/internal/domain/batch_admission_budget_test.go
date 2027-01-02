package domain

import (
	"strings"
	"testing"
	"time"
)

func TestBoundedAdmissionSeparatesConcurrencyAndUniqueBudget(t *testing.T) {
	now := time.Date(2027, 1, 2, 1, 0, 0, 0, time.UTC)
	a := TaskBudgetKey{Project: "repo", Task: "issue:42"}
	b := TaskBudgetKey{Project: "repo", Task: "issue:43"}
	budget := NightTaskBudget{WindowID: "night-1", OpensAt: now.Add(-time.Hour), ClosesAt: now.Add(time.Hour), MaxUniqueTasks: 2, Charged: []TaskBudgetKey{a, a}}
	capacity := AdmissionCapacity{WindowID: budget.WindowID, HostID: "host-a", ObservedAt: now.Add(-time.Minute), ValidUntil: now.Add(time.Minute), Complete: true, OccupancyDigest: strings.Repeat("a", 64), MaxWorkers: 2, Occupied: 1}
	candidate := BoundedAdmission{WindowID: budget.WindowID, HostID: capacity.HostID, Task: b, Approved: true}
	check := func(name string, bgt NightTaskBudget, observed AdmissionCapacity, task BoundedAdmission, at time.Time, want BoundedDecision) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			if got := PreviewBoundedAdmission(at, bgt, observed, task); got != want {
				t.Fatalf("got %+v want %+v", got, want)
			}
		})
	}
	check("distinct task uses final night slot", budget, capacity, candidate, now, BoundedDecision{Admit: true, Charge: true})
	if len(budget.Charged) != 2 || capacity.Occupied != 1 {
		t.Fatal("preview mutated input")
	}
	full := budget
	full.Charged = append(append([]TaskBudgetKey(nil), budget.Charged...), b)
	check("retry same task costs no additional slot", full, capacity, candidate, now, BoundedDecision{Admit: true})
	third := candidate
	third.Task = TaskBudgetKey{Project: "other", Task: "issue:43"}
	check("same issue number different project not same task", full, capacity, third, now, BoundedDecision{Reason: "night_task_budget_exhausted"})
	fullWorkers := capacity
	fullWorkers.Occupied = 2
	check("already charged cannot bypass worker cap", full, fullWorkers, candidate, now, BoundedDecision{Reason: "worker_capacity_exhausted"})
	unknown := candidate
	unknown.UnknownOutcome = true
	check("unknown result never retries by budget alone", full, capacity, unknown, now, BoundedDecision{Reason: "task_already_active_or_unsettled"})
	active := candidate
	active.AlreadyActive = true
	check("active task cannot duplicate", budget, capacity, active, now, BoundedDecision{Reason: "task_already_active_or_unsettled", RemainingUnique: 1})
	unapproved := candidate
	unapproved.Approved = false
	check("unapproved task held", budget, capacity, unapproved, now, BoundedDecision{Reason: "task_not_approved"})
	otherHost := candidate
	otherHost.HostID = "host-b"
	check("mixed host held", budget, capacity, otherHost, now, BoundedDecision{Reason: "capacity_unverified", RemainingUnique: 1})
	stale := capacity
	stale.ValidUntil = now
	check("stale capacity held", budget, stale, candidate, now, BoundedDecision{Reason: "capacity_unverified", RemainingUnique: 1})
	incomplete := capacity
	incomplete.Complete = false
	check("partial capacity held", budget, incomplete, candidate, now, BoundedDecision{Reason: "capacity_unverified", RemainingUnique: 1})
	check("expired night held", budget, capacity, candidate, budget.ClosesAt, BoundedDecision{Reason: "night_budget_unavailable"})
	check("future night held", budget, capacity, candidate, budget.OpensAt.Add(-time.Nanosecond), BoundedDecision{Reason: "night_budget_unavailable"})
	unlimited := budget
	unlimited.MaxUniqueTasks = 0
	check("unconfigured limit held", unlimited, capacity, candidate, now, BoundedDecision{Reason: "night_budget_unavailable"})
	corrupt := budget
	corrupt.Charged = []TaskBudgetKey{{Project: "repo", Task: " "}}
	check("invalid charge receipt held", corrupt, capacity, candidate, now, BoundedDecision{Reason: "night_budget_evidence_invalid"})
	invalidDigest := capacity
	invalidDigest.OccupancyDigest = "not-hex"
	check("malformed occupancy digest held", budget, invalidDigest, candidate, now, BoundedDecision{Reason: "capacity_unverified", RemainingUnique: 1})
	negativeCDC := capacity
	negativeCDC.CDCSequence = -1
	check("invalid CDC sequence held", budget, negativeCDC, candidate, now, BoundedDecision{Reason: "capacity_unverified", RemainingUnique: 1})

}
