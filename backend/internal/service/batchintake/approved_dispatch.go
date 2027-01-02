package batchintake

import (
	"slices"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacityobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// approvedDispatchMode is deliberately private. There is no live mode switch:
// the ordinary drain and restart recovery do not yet exclude approved-window
// members. The zero value must never select the bounded path.
type approvedDispatchMode uint8

const approvedDispatchOffline approvedDispatchMode = 1

// approvedDispatchScope is a projection from a future trusted store/route
// adapter, not request input. Exclusive means both the ordinary claim and
// recovery selectors are durably prevented from touching this member. A
// nominal plan label, local mutex or configured cap does not establish that.
// This offline contract has no producer in production.
type approvedDispatchScope struct {
	Mode      approvedDispatchMode
	Identity  capacityobs.AdmissionIdentity
	WindowID  string
	ItemID    domain.BatchIntakeItemID
	BatchID   string
	RequestID string
	Task      domain.TaskBudgetKey
	Exclusive bool
	Approved  bool
}

func approvedDispatchText(v string) bool { return v != "" && strings.TrimSpace(v) == v }

func (s approvedDispatchScope) matches(item domain.BatchIntakeItem) bool {
	return s.Mode == approvedDispatchOffline && s.Exclusive && s.Approved &&
		approvedDispatchText(s.Identity.HostID) &&
		approvedDispatchText(s.Identity.DaemonIncarnation) &&
		approvedDispatchText(s.Identity.DatabaseIncarnation) &&
		approvedDispatchText(s.WindowID) && approvedDispatchText(string(s.ItemID)) &&
		approvedDispatchText(s.BatchID) && approvedDispatchText(s.RequestID) &&
		approvedDispatchText(s.Task.Project) && approvedDispatchText(s.Task.Task) &&
		s.ItemID == item.ID && s.BatchID == item.BatchID &&
		s.RequestID == item.SpawnClientRequestID && s.Task.Project == string(item.ProjectID)
}

// previewApprovedDispatch proposes a reservation only. The existing
// ReserveApprovedBatchRunItem must still recheck scope, receipt, lease,
// occupancy and trusted clock atomically. No returned value permits Spawn.
// Route/dependency facts must come from the trusted current route and existing
// dependenciesConfirmed, never from a caller's assertion or nominal plan.
func previewApprovedDispatch(scope approvedDispatchScope, budget domain.NightTaskBudget,
	item domain.BatchIntakeItem, observation capacityobs.AdmissionObservation, now time.Time,
	dependenciesConfirmed, routingConfirmed bool,
) (domain.BoundedDecision, domain.AdmissionCapacity) {
	hold := func(reason string) (domain.BoundedDecision, domain.AdmissionCapacity) {
		return domain.BoundedDecision{Reason: reason}, domain.AdmissionCapacity{}
	}
	if !scope.matches(item) || budget.WindowID != scope.WindowID {
		return hold("approved_dispatch_scope_unconfirmed")
	}
	if item.Status != domain.BatchIntakePending || item.SessionID != nil ||
		item.AttemptCount != 0 || item.ClaimedAt != nil || item.LeaseExpiresAt != nil ||
		item.FinishedAt != nil || item.Plan == nil || item.Plan.UnknownOutcome {
		// No retry/lease-expiry inference. Current recovery cannot prove that
		// a previous attempt caused no external effect.
		return hold("approved_dispatch_attempt_unsettled")
	}
	if !dependenciesConfirmed || !routingConfirmed ||
		len(item.Plan.AllowedHosts) == 0 || !slices.Contains(item.Plan.AllowedHosts, scope.Identity.HostID) {
		return hold("approved_dispatch_preconditions_unconfirmed")
	}
	capacity, ok := observation.CapacityFor(scope.Identity, scope.WindowID, now)
	if !ok {
		return hold("capacity_unverified")
	}
	decision := domain.PreviewBoundedAdmission(now, budget, capacity, domain.BoundedAdmission{
		WindowID: scope.WindowID, HostID: scope.Identity.HostID, Task: scope.Task, Approved: true,
	})
	if !decision.Admit {
		return decision, domain.AdmissionCapacity{}
	}
	// A pending first attempt with an existing task charge is not proof of
	// same-item ownership. Existing durable store admission is authoritative,
	// but this narrower first-attempt preview never proposes a replay.
	if !decision.Charge {
		return hold("approved_dispatch_receipt_unconfirmed")
	}
	return decision, capacity
}

// approvedDispatchReceipt projects the existing immutable
// Store.ReadApprovedBatchRunReceipt result. The current attempt/claim must
// independently be read from the exact owned row. No receipt is synthesized.
type approvedDispatchReceipt struct {
	Identity             capacityobs.AdmissionIdentity
	WindowID             string
	ItemID               domain.BatchIntakeItemID
	Task                 domain.TaskBudgetKey
	SpawnClientRequestID string
	FirstAttemptCount    int64
	FirstClaimedAt       time.Time
}

// approvedSeedEvidence projects a current trusted session read by the stable
// client request. A successful Spawn return alone is not a committed seed.
// A missing or ambiguous observation is not permission to replay or release.
type approvedSeedEvidence struct {
	Identity                    capacityobs.AdmissionIdentity
	Found, Ambiguous, Committed bool
	ID                          domain.SessionID
	ProjectID                   domain.ProjectID
	Kind                        domain.SessionKind
	ClientRequestID             string
	ClientRequestHash           string
}

type approvedReconcileDecision struct {
	Link          bool
	AlreadyLinked bool
	SessionID     domain.SessionID
	Attempt       int64
	Reason        string
}

// reconcileApprovedDispatch is a read-only proposal for the EXISTING
// MarkBatchIntakeItemStarted attempt CAS, never Complete, Release, or Spawn.
// It may reconcile a known first attempt after lease/window expiry, provided
// the same durable claim still owns the item. Unknown outcomes remain charged
// and held. A future adapter must bind the current database incarnation and
// perform the actual link CAS against the same committed session evidence.
func reconcileApprovedDispatch(scope approvedDispatchScope, item domain.BatchIntakeItem,
	receipt *approvedDispatchReceipt, seed approvedSeedEvidence,
) approvedReconcileDecision {
	hold := func(reason string) approvedReconcileDecision { return approvedReconcileDecision{Reason: reason} }
	if !scope.matches(item) || item.Status != domain.BatchIntakeClaimed ||
		item.AttemptCount != 1 || item.Plan == nil || item.ClaimedAt == nil || item.ClaimedAt.IsZero() {
		return hold("approved_dispatch_claim_unconfirmed")
	}
	if receipt == nil || receipt.Identity != scope.Identity || receipt.WindowID != scope.WindowID ||
		receipt.ItemID != item.ID || receipt.Task != scope.Task ||
		receipt.SpawnClientRequestID != item.SpawnClientRequestID ||
		receipt.FirstAttemptCount != item.AttemptCount || receipt.FirstClaimedAt.IsZero() ||
		!receipt.FirstClaimedAt.Equal(*item.ClaimedAt) {
		return hold("approved_dispatch_receipt_unconfirmed")
	}
	if seed.Identity != scope.Identity || !seed.Found || seed.Ambiguous || !seed.Committed ||
		!approvedDispatchText(string(seed.ID)) || seed.Kind != domain.KindWorker ||
		seed.ProjectID != item.ProjectID || seed.ClientRequestID != item.SpawnClientRequestID ||
		seed.ClientRequestHash != "v1:"+item.SpawnClientRequestID {
		return hold("approved_dispatch_seed_unconfirmed")
	}
	if item.SessionID != nil {
		if *item.SessionID != seed.ID {
			return hold("approved_dispatch_seed_mismatch")
		}
		return approvedReconcileDecision{AlreadyLinked: true, SessionID: seed.ID, Attempt: item.AttemptCount, Reason: "approved_dispatch_already_linked"}
	}
	return approvedReconcileDecision{Link: true, SessionID: seed.ID, Attempt: item.AttemptCount, Reason: "approved_dispatch_link_proposed"}
}
