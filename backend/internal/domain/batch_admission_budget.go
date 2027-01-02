package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// TaskBudgetKey is an already canonical, owner-approved task identity.
// The caller must reuse the same identity across aliases, retries and restarts.
type TaskBudgetKey struct {
	Project, Task string
}

// NightTaskBudget is the immutable limit for one owner-approved run window.
// Charged contains durable reservations, not attempt counts or completions.
// Unknown or failed launches keep their charge; retrying the same task never
// spends a second unique-task slot.
type NightTaskBudget struct {
	WindowID          string
	OpensAt, ClosesAt time.Time
	MaxUniqueTasks    int
	Charged           []TaskBudgetKey
}

// AdmissionCapacity is complete, current daemon evidence. Occupied includes
// distinct live workers and unlinked dispatch claims, counted exactly once.
// A paused or unknown worker still occupies capacity. A display-only quota
// snapshot or a nominal account name cannot establish this evidence.
type AdmissionCapacity struct {
	WindowID, HostID       string
	ObservedAt, ValidUntil time.Time
	Complete               bool
	MaxWorkers, Occupied   int
	DurableFloor           int
	ReservationRevision    int64
	CDCSequence            int64
	OccupancyDigest        string
}

// AdmissionObservationBasis is the compact transaction-consistent store read.
// A trusted inventory must bind its observation to these values. A prior
// observation is discarded on daemon/database replacement or restart.
type AdmissionObservationBasis struct {
	WindowID, HostID                 string
	DurableFloor                     int
	ReservationRevision, CDCSequence int64
	OccupancyDigest                  string
}

// BoundedAdmission is the candidate's durable approved scope. Preconditions
// remain in the existing enqueue, dependency, spawn and ownership fences.
type BoundedAdmission struct {
	WindowID, HostID                        string
	Task                                    TaskBudgetKey
	Approved, AlreadyActive, UnknownOutcome bool
}

// BoundedDecision describes a proposed reservation, not launch authorization.
// Charge must be persisted atomically with the claim and capacity check
// before invoking the existing spawner. Do not call this from an unrelated
// scheduler or a non-transactional client.
type BoundedDecision struct {
	Admit, Charge   bool
	RemainingUnique int
	Reason          string
}

func validTaskBudgetKey(key TaskBudgetKey) bool {
	return key.Project != "" && key.Task != "" &&
		strings.TrimSpace(key.Project) == key.Project && strings.TrimSpace(key.Task) == key.Task
}

// PreviewBoundedAdmission keeps the concurrency ceiling independent of the
// per-night unique task ceiling. No wall-clock fallback, work or DB mutation.
// Adapted from Dark Factory's distinct chargedTaskIds/run taskLimit mechanism;
// the durable AO lease remains the only launch reservation authority.
func PreviewBoundedAdmission(now time.Time, budget NightTaskBudget, capacity AdmissionCapacity, candidate BoundedAdmission) BoundedDecision {
	hold := func(reason string) BoundedDecision { return BoundedDecision{Reason: reason} }
	if budget.WindowID == "" || candidate.WindowID != budget.WindowID || now.IsZero() ||
		budget.OpensAt.IsZero() || !budget.ClosesAt.After(budget.OpensAt) ||
		now.Before(budget.OpensAt) || !now.Before(budget.ClosesAt) || budget.MaxUniqueTasks <= 0 {
		return hold("night_budget_unavailable")
	}
	if !candidate.Approved || !validTaskBudgetKey(candidate.Task) {
		return hold("task_not_approved")
	}
	charged := make(map[TaskBudgetKey]bool, len(budget.Charged))
	for _, key := range budget.Charged {
		if !validTaskBudgetKey(key) {
			return hold("night_budget_evidence_invalid")
		}
		charged[key] = true
	}
	if len(charged) > budget.MaxUniqueTasks {
		return hold("night_budget_evidence_invalid")
	}
	remaining := budget.MaxUniqueTasks - len(charged)
	hold = func(reason string) BoundedDecision {
		return BoundedDecision{Reason: reason, RemainingUnique: remaining}
	}
	if candidate.AlreadyActive || candidate.UnknownOutcome {
		return hold("task_already_active_or_unsettled")
	}
	digest, digestErr := hex.DecodeString(capacity.OccupancyDigest)
	if digestErr != nil || len(digest) != sha256.Size || capacity.CDCSequence < 0 || !capacity.Complete || capacity.WindowID != candidate.WindowID || capacity.HostID == "" || candidate.HostID != capacity.HostID ||
		capacity.ObservedAt.IsZero() || capacity.ObservedAt.After(now) ||
		!capacity.ValidUntil.After(now) || capacity.MaxWorkers <= 0 || capacity.Occupied < 0 || capacity.DurableFloor < 0 ||
		capacity.Occupied < capacity.DurableFloor || capacity.ReservationRevision < 0 {
		return hold("capacity_unverified")
	}
	if capacity.Occupied >= capacity.MaxWorkers {
		return hold("worker_capacity_exhausted")
	}
	newTask := !charged[candidate.Task]
	if newTask && remaining == 0 {
		return hold("night_task_budget_exhausted")
	}
	if newTask {
		remaining--
	}
	return BoundedDecision{Admit: true, Charge: newTask, RemainingUnique: remaining}
}
