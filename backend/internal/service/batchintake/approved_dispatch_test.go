package batchintake

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/capacityobs"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

type approvedDispatchFixtureReader struct {
	basis     capacityobs.AdmissionBasisSnapshot
	inventory capacityobs.AdmissionInventory
}

func (f approvedDispatchFixtureReader) ReadAdmissionBasis(context.Context, string) (capacityobs.AdmissionBasisSnapshot, error) {
	return f.basis, nil
}

func (f approvedDispatchFixtureReader) ScanAdmissionInventory(context.Context) (capacityobs.AdmissionInventory, error) {
	return f.inventory, nil
}

type approvedDispatchFixture struct {
	scope               approvedDispatchScope
	budget              domain.NightTaskBudget
	item                domain.BatchIntakeItem
	now                 time.Time
	observation         capacityobs.AdmissionObservation
	dependencies, route bool
}

func newApprovedDispatchFixture(t *testing.T, occupied, limit int) approvedDispatchFixture {
	t.Helper()
	now := time.Unix(1_700_000_000, 0).UTC()
	identity := capacityobs.AdmissionIdentity{HostID: "host", DaemonIncarnation: "daemon-1", DatabaseIncarnation: "db-1"}
	scope := approvedDispatchScope{Mode: approvedDispatchOffline, Identity: identity, WindowID: "window",
		ItemID: "item", BatchID: "batch", RequestID: "request", Task: domain.TaskBudgetKey{Project: "project", Task: "issue-1"}, Exclusive: true, Approved: true}
	inventory := capacityobs.AdmissionInventory{Identity: identity, Complete: true, Workers: []capacityobs.LogicalWorker{}, StartedAt: now, ObservedAt: now}
	for i := 0; i < occupied; i++ {
		inventory.Workers = append(inventory.Workers, capacityobs.LogicalWorker{Owner: "external", ID: string(rune('a' + i)), Generation: "runtime"})
	}
	reader := approvedDispatchFixtureReader{basis: capacityobs.AdmissionBasisSnapshot{Identity: identity,
		AdmissionOccupancyMembership: domain.AdmissionOccupancyMembership{
			Basis:   domain.AdmissionObservationBasis{WindowID: scope.WindowID, HostID: identity.HostID, OccupancyDigest: strings.Repeat("a", 64)},
			Workers: []domain.AdmissionWorkerMember{}, UnlinkedClaims: []string{},
		}}, inventory: inventory}
	observation := capacityobs.ObserveAdmission(t.Context(), identity, capacityobs.AdmissionPolicy{WindowID: scope.WindowID, MaxWorkers: limit, MaxAge: time.Minute}, reader, func() time.Time { return now })
	return approvedDispatchFixture{
		scope: scope, budget: domain.NightTaskBudget{WindowID: scope.WindowID, OpensAt: now.Add(-time.Hour), ClosesAt: now.Add(time.Hour), MaxUniqueTasks: 3},
		item: domain.BatchIntakeItem{ID: scope.ItemID, BatchID: scope.BatchID, ProjectID: "project", SpawnClientRequestID: scope.RequestID,
			Status: domain.BatchIntakePending, Plan: &domain.BatchIntakePlanFacts{AllowedHosts: []string{"host"}}},
		now: now, observation: observation, dependencies: true, route: true,
	}
}

func (f approvedDispatchFixture) preview() (domain.BoundedDecision, domain.AdmissionCapacity) {
	return previewApprovedDispatch(f.scope, f.budget, f.item, f.observation, f.now, f.dependencies, f.route)
}

func TestApprovedDispatchFirstAttemptPreview(t *testing.T) {
	f := newApprovedDispatchFixture(t, 2, 3)
	d, capacity := f.preview()
	if !d.Admit || !d.Charge || d.RemainingUnique != 2 || !capacity.Complete || capacity.Occupied != 2 {
		t.Fatalf("reservation proposal=%+v capacity=%+v", d, capacity)
	}
	full := newApprovedDispatchFixture(t, 3, 3)
	if d, c := full.preview(); d.Admit || d.Reason != "worker_capacity_exhausted" || c.Complete {
		t.Fatalf("full capacity proposal=%+v capacity=%+v", d, c)
	}
	for _, tc := range []struct {
		name   string
		mutate func(*approvedDispatchFixture)
	}{
		{"default singleton", func(f *approvedDispatchFixture) { f.scope.Mode = 0 }},
		{"no durable isolation", func(f *approvedDispatchFixture) { f.scope.Exclusive = false }},
		{"no approved owner", func(f *approvedDispatchFixture) { f.scope.Approved = false }},
		{"wrong window", func(f *approvedDispatchFixture) { f.budget.WindowID = "else" }},
		{"wrong item", func(f *approvedDispatchFixture) { f.item.ID = "else" }},
		{"wrong batch", func(f *approvedDispatchFixture) { f.item.BatchID = "else" }},
		{"wrong project", func(f *approvedDispatchFixture) { f.item.ProjectID = "else" }},
		{"wrong request", func(f *approvedDispatchFixture) { f.item.SpawnClientRequestID = "else" }},
		{"missing daemon incarnation", func(f *approvedDispatchFixture) { f.scope.Identity.DaemonIncarnation = "" }},
		{"replacement database", func(f *approvedDispatchFixture) { f.scope.Identity.DatabaseIncarnation = "db-2" }},
		{"legacy plan", func(f *approvedDispatchFixture) { f.item.Plan = nil }},
		{"unknown outcome", func(f *approvedDispatchFixture) { f.item.Plan.UnknownOutcome = true }},
		{"unconfirmed dependency", func(f *approvedDispatchFixture) { f.dependencies = false }},
		{"unconfirmed physical route", func(f *approvedDispatchFixture) { f.route = false }},
		{"nominal host missing", func(f *approvedDispatchFixture) { f.item.Plan.AllowedHosts = nil }},
		{"foreign host", func(f *approvedDispatchFixture) { f.item.Plan.AllowedHosts = []string{"else"} }},
		{"retry without effect proof", func(f *approvedDispatchFixture) { f.item.AttemptCount = 1 }},
		{"already claimed", func(f *approvedDispatchFixture) { f.item.Status = domain.BatchIntakeClaimed }},
		{"missing observation", func(f *approvedDispatchFixture) { f.observation = capacityobs.AdmissionObservation{} }},
		{"expired observation", func(f *approvedDispatchFixture) { f.now = f.now.Add(time.Minute) }},
		{"expired approval", func(f *approvedDispatchFixture) { f.budget.ClosesAt = f.now }},
		{"charge without receipt", func(f *approvedDispatchFixture) { f.budget.Charged = []domain.TaskBudgetKey{f.scope.Task} }},
		{"task cap", func(f *approvedDispatchFixture) {
			f.budget.Charged = []domain.TaskBudgetKey{{Project: "project", Task: "a"}, {Project: "project", Task: "b"}, {Project: "project", Task: "c"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newApprovedDispatchFixture(t, 2, 3)
			tc.mutate(&f)
			if d, c := f.preview(); d.Admit || d.Charge || d.Reason == "" || c.Complete {
				t.Fatalf("unsafe reservation proposal %+v capacity %+v", d, c)
			}
		})
	}
}

func approvedClaimFixture(t *testing.T) (approvedDispatchFixture, approvedDispatchReceipt, approvedSeedEvidence) {
	t.Helper()
	f := newApprovedDispatchFixture(t, 2, 3)
	f.item.Status = domain.BatchIntakeClaimed
	f.item.AttemptCount = 1
	f.item.ClaimedAt = &f.now
	expires := f.now.Add(time.Second)
	f.item.LeaseExpiresAt = &expires
	receipt := approvedDispatchReceipt{Identity: f.scope.Identity, WindowID: f.scope.WindowID, ItemID: f.item.ID,
		Task: f.scope.Task, SpawnClientRequestID: f.item.SpawnClientRequestID, FirstAttemptCount: 1, FirstClaimedAt: f.now}
	seed := approvedSeedEvidence{Identity: f.scope.Identity, Found: true, Committed: true,
		ID: "session", ProjectID: f.item.ProjectID, Kind: domain.KindWorker, ClientRequestID: f.item.SpawnClientRequestID,
		ClientRequestHash: "v1:" + f.item.SpawnClientRequestID}
	return f, receipt, seed
}

func TestApprovedDispatchReconcilesCommittedFirstSeedNotAnotherSpawn(t *testing.T) {
	f, receipt, seed := approvedClaimFixture(t)
	// Expired lease is not a reason to free an unsettled claim. With the
	// same current attempt and exact committed seed, propose only its link.
	f.now = f.now.Add(time.Hour)
	d := reconcileApprovedDispatch(f.scope, f.item, &receipt, seed)
	if !d.Link || d.AlreadyLinked || d.SessionID != seed.ID || d.Attempt != 1 {
		t.Fatalf("link proposal %+v", d)
	}
	if d, _ := f.preview(); d.Admit {
		t.Fatalf("claimed row proposed for another dispatch %+v", d)
	}
	// The future adapter applies only the existing attempt CAS. A successful
	// fixture readback must no longer propose even a second link.
	f.item.SessionID = &seed.ID
	if d := reconcileApprovedDispatch(f.scope, f.item, &receipt, seed); d.Link || !d.AlreadyLinked || d.SessionID != seed.ID {
		t.Fatalf("linked replay %+v", d)
	}
}

func TestApprovedDispatchHoldsUnknownOrForeignSeed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*approvedDispatchFixture, *approvedDispatchReceipt, *approvedSeedEvidence)
	}{
		{"legacy scope", func(f *approvedDispatchFixture, _ *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			f.scope.Mode = 0
		}},
		{"legacy recovery not excluded", func(f *approvedDispatchFixture, _ *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			f.scope.Exclusive = false
		}},
		{"changed attempt", func(f *approvedDispatchFixture, _ *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			f.item.AttemptCount = 2
		}},
		{"not current claim", func(f *approvedDispatchFixture, _ *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			f.item.Status = domain.BatchIntakePending
		}},
		{"wrong receipt item", func(_ *approvedDispatchFixture, r *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			r.ItemID = "other"
		}},
		{"wrong receipt scope", func(_ *approvedDispatchFixture, r *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			r.WindowID = "other"
		}},
		{"wrong receipt task", func(_ *approvedDispatchFixture, r *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			r.Task.Task = "other"
		}},
		{"wrong receipt time", func(_ *approvedDispatchFixture, r *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			r.FirstClaimedAt = r.FirstClaimedAt.Add(time.Nanosecond)
		}},
		{"wrong receipt request", func(_ *approvedDispatchFixture, r *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			r.SpawnClientRequestID = "other"
		}},
		{"stale receipt database", func(_ *approvedDispatchFixture, r *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			r.Identity.DatabaseIncarnation = "old"
		}},
		{"missing seed", func(_ *approvedDispatchFixture, _ *approvedDispatchReceipt, s *approvedSeedEvidence) { s.Found = false }},
		{"ambiguous seed", func(_ *approvedDispatchFixture, _ *approvedDispatchReceipt, s *approvedSeedEvidence) {
			s.Ambiguous = true
		}},
		{"uncommitted seed", func(_ *approvedDispatchFixture, _ *approvedDispatchReceipt, s *approvedSeedEvidence) {
			s.Committed = false
		}},
		{"old daemon seed", func(_ *approvedDispatchFixture, _ *approvedDispatchReceipt, s *approvedSeedEvidence) {
			s.Identity.DaemonIncarnation = "old"
		}},
		{"foreign project", func(_ *approvedDispatchFixture, _ *approvedDispatchReceipt, s *approvedSeedEvidence) {
			s.ProjectID = "other"
		}},
		{"foreign request", func(_ *approvedDispatchFixture, _ *approvedDispatchReceipt, s *approvedSeedEvidence) {
			s.ClientRequestID = "other"
		}},
		{"foreign request hash", func(_ *approvedDispatchFixture, _ *approvedDispatchReceipt, s *approvedSeedEvidence) {
			s.ClientRequestHash = "v1:other"
		}},
		{"missing session ID", func(_ *approvedDispatchFixture, _ *approvedDispatchReceipt, s *approvedSeedEvidence) { s.ID = "" }},
		{"non-worker seed", func(_ *approvedDispatchFixture, _ *approvedDispatchReceipt, s *approvedSeedEvidence) {
			s.Kind = domain.KindOrchestrator
		}},
		{"already linked other session", func(f *approvedDispatchFixture, _ *approvedDispatchReceipt, _ *approvedSeedEvidence) {
			other := domain.SessionID("other")
			f.item.SessionID = &other
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, receipt, seed := approvedClaimFixture(t)
			tc.mutate(&f, &receipt, &seed)
			if d := reconcileApprovedDispatch(f.scope, f.item, &receipt, seed); d.Link || d.AlreadyLinked || d.Attempt != 0 || d.SessionID != "" || d.Reason == "" {
				t.Fatalf("unsafe reconciliation %+v", d)
			}
		})
	}
	f, _, seed := approvedClaimFixture(t)
	if d := reconcileApprovedDispatch(f.scope, f.item, nil, seed); d.Link || d.AlreadyLinked || d.Reason != "approved_dispatch_receipt_unconfirmed" {
		t.Fatalf("missing receipt %+v", d)
	}
}
