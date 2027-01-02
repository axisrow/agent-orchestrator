package store_test

import (
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

func TestApprovedBatchRunAtomicChargeAndCapacity(t *testing.T) {
	s := newTestStore(t)
	seedProject(t, s, "batched")
	now := batchIntakeNow
	items := batchIntakePlan("night-fixture", 3)
	approved := make([]store.ApprovedRunItem, 0, len(items))
	for i := range items {
		items[i].Plan = &domain.BatchIntakePlanFacts{SpawnIssue: string(items[i].ID)}
		approved = append(approved, store.ApprovedRunItem{
			Item: items[i], Task: domain.TaskBudgetKey{Project: "batched", Task: string(items[i].ID)},
		})
	}
	stored, err := s.EnqueueBatchIntake(t.Context(), items)
	if err != nil {
		t.Fatal(err)
	}
	for i := range approved {
		approved[i].Item = stored[i]
	}
	budget := domain.NightTaskBudget{WindowID: "night", OpensAt: now.Add(-time.Hour), ClosesAt: now.Add(time.Hour), MaxUniqueTasks: 2}
	if err := s.OpenApprovedBatchRun(t.Context(), budget, "host", 2, approved); err != nil {
		t.Fatal(err)
	}
	if err := s.OpenApprovedBatchRun(t.Context(), domain.NightTaskBudget{WindowID: "bypass", OpensAt: budget.OpensAt, ClosesAt: budget.ClosesAt, MaxUniqueTasks: 100}, "host", 100, approved); err == nil {
		t.Fatal("overlapping night replaced immutable cap")
	}

	capacity := domain.AdmissionCapacity{WindowID: budget.WindowID, HostID: "host", ObservedAt: now, ValidUntil: now.Add(time.Minute), Complete: true, MaxWorkers: 2}
	refresh := func(occupied int, wantFloor int, wantRevision int64) {
		t.Helper()
		basis, err := s.ReadApprovedBatchRunOccupancyBasis(t.Context(), budget.WindowID)
		if err != nil || basis.HostID != capacity.HostID || basis.WindowID != capacity.WindowID || basis.DurableFloor != wantFloor || basis.ReservationRevision != wantRevision {
			t.Fatalf("basis %+v err=%v", basis, err)
		}
		capacity.Occupied, capacity.DurableFloor, capacity.ReservationRevision = occupied, basis.DurableFloor, basis.ReservationRevision
		capacity.CDCSequence, capacity.OccupancyDigest = basis.CDCSequence, basis.OccupancyDigest
	}
	refresh(0, 0, 0)
	type result struct {
		item     domain.BatchIntakeItem
		decision domain.BoundedDecision
		err      error
	}
	reserve := func(item domain.BatchIntakeItem, observed domain.AdmissionCapacity, retry bool) result {
		row, decision, err := s.ReserveApprovedBatchRunItem(t.Context(), budget.WindowID, item, observed, true, true, retry, func() time.Time { return now }, now.Add(30*time.Second))
		return result{row, decision, err}
	}
	// Both calls carry the same initial capacity observation. The second may
	// not reserve against the stale zero-occupied snapshot after the first
	// commits its claim. A fresh complete observation permits the second.
	start := make(chan struct{})
	results := make(chan result, 2)
	var group sync.WaitGroup
	for i := 0; i < 2; i++ {
		group.Add(1)
		go func(i int) { defer group.Done(); <-start; results <- reserve(stored[i], capacity, false) }(i)
	}
	close(start)
	group.Wait()
	close(results)
	var first domain.BatchIntakeItem
	for r := range results {
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.decision.Admit {
			if first.ID != "" || !r.decision.Charge {
				t.Fatalf("duplicate/stale reservation: %+v", r)
			}
			first = r.item
		} else if r.decision.Reason != "capacity_evidence_changed" {
			t.Fatalf("unexpected hold: %+v", r)
		}
	}
	if first.ID == "" {
		t.Fatal("no initial reservation")
	}
	other := stored[0]
	if other.ID == first.ID {
		other = stored[1]
	}
	refresh(1, 1, 1)
	second := reserve(other, capacity, false)
	if second.err != nil || !second.decision.Admit || !second.decision.Charge || second.decision.RemainingUnique != 0 {
		t.Fatalf("second reservation: %+v", second)
	}
	refresh(2, 2, 2)
	third := reserve(stored[2], capacity, false)
	if third.err != nil || third.decision.Reason != "worker_capacity_exhausted" {
		t.Fatalf("worker cap: %+v", third)
	}
	if ok, err := s.ReleaseBatchIntakeItem(t.Context(), first.ID, first.AttemptCount, "verified no effect", now); err != nil || !ok {
		t.Fatalf("release: %v %v", ok, err)
	}
	refresh(1, 1, 2)
	third = reserve(stored[2], capacity, false)
	if third.err != nil || third.decision.Reason != "night_task_budget_exhausted" {
		t.Fatalf("released slot refunded unique task: %+v", third)
	}
	pending, ok, err := s.GetBatchIntakeItem(t.Context(), first.ID)
	if err != nil || !ok {
		t.Fatalf("pending: %v %v", ok, err)
	}
	retry := reserve(pending, capacity, false)
	if retry.err != nil || retry.decision.Reason != "retry_evidence_unconfirmed" {
		t.Fatalf("unknown retry: %+v", retry)
	}
	retry = reserve(pending, capacity, true)
	if retry.err != nil || !retry.decision.Admit || retry.decision.Charge || retry.item.AttemptCount != 2 {
		t.Fatalf("same-item retry charged again: %+v", retry)
	}
}

// External workers may dominate the count: comparing only Occupied>=floor
// does not consume an observation after one successful reservation.
func TestApprovedBatchRunExternalOccupancyConsumesExactBasis(t *testing.T) {
	s := newTestStore(t)
	seedProject(t, s, "batched")
	seedBatchSession(t, s, "batched")
	seedBatchSession(t, s, "batched")
	now := batchIntakeNow
	items := batchIntakePlan("external-floor", 2)
	for i := range items {
		items[i].Plan = &domain.BatchIntakePlanFacts{SpawnIssue: string(items[i].ID)}
	}
	stored, err := s.EnqueueBatchIntake(t.Context(), items)
	if err != nil {
		t.Fatal(err)
	}
	approved := []store.ApprovedRunItem{
		{Item: stored[0], Task: domain.TaskBudgetKey{Project: "batched", Task: "i1"}},
		{Item: stored[1], Task: domain.TaskBudgetKey{Project: "batched", Task: "i2"}},
	}
	budget := domain.NightTaskBudget{WindowID: "external", OpensAt: now.Add(-time.Hour), ClosesAt: now.Add(time.Hour), MaxUniqueTasks: 2}
	if err := s.OpenApprovedBatchRun(t.Context(), budget, "host", 11, approved); err != nil {
		t.Fatal(err)
	}
	basis, err := s.ReadApprovedBatchRunOccupancyBasis(t.Context(), budget.WindowID)
	if err != nil || basis.HostID != "host" || basis.DurableFloor != 2 || basis.ReservationRevision != 0 {
		t.Fatalf("basis %+v: %v", basis, err)
	}
	capacity := domain.AdmissionCapacity{WindowID: budget.WindowID, HostID: basis.HostID, ObservedAt: now, ValidUntil: now.Add(time.Minute), Complete: true, MaxWorkers: 11, Occupied: 10, DurableFloor: basis.DurableFloor, ReservationRevision: basis.ReservationRevision, CDCSequence: basis.CDCSequence, OccupancyDigest: basis.OccupancyDigest}
	type result struct {
		decision domain.BoundedDecision
		err      error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for i := range stored {
		go func(i int) {
			<-start
			_, d, e := s.ReserveApprovedBatchRunItem(t.Context(), budget.WindowID, stored[i], capacity, true, true, false, func() time.Time { return now }, now.Add(time.Second))
			results <- result{d, e}
		}(i)
	}
	close(start)
	admitted, held := 0, 0
	for range stored {
		r := <-results
		if r.err != nil {
			t.Fatal(r.err)
		}
		if r.decision.Admit {
			admitted++
		} else if r.decision.Reason == "capacity_evidence_changed" {
			held++
		} else {
			t.Fatalf("unexpected result %+v", r)
		}
	}
	if admitted != 1 || held != 1 {
		t.Fatalf("stale observation reused: admitted=%d held=%d", admitted, held)
	}
	basis, err = s.ReadApprovedBatchRunOccupancyBasis(t.Context(), budget.WindowID)
	if err != nil || basis.DurableFloor != 3 || basis.ReservationRevision != 1 {
		t.Fatalf("new basis %+v: %v", basis, err)
	}
}

// A fresh manual seed uses the unchanged existing store writer. Even if it is
// deleted before the next automated admission, the original observation is
// stale: retained CDC high water survives the session-owned event deletion.
func TestApprovedBatchRunManualSeedABAHoldsOnlyAutomation(t *testing.T) {
	s := newTestStore(t)
	seedProject(t, s, "batched")
	now := batchIntakeNow
	items := batchIntakePlan("manual-aba", 1)
	items[0].Plan = &domain.BatchIntakePlanFacts{SpawnIssue: "fixture/repo#42"}
	stored, err := s.EnqueueBatchIntake(t.Context(), items)
	if err != nil {
		t.Fatal(err)
	}
	budget := domain.NightTaskBudget{WindowID: "manual-aba", OpensAt: now.Add(-time.Hour), ClosesAt: now.Add(time.Hour), MaxUniqueTasks: 1}
	if err := s.OpenApprovedBatchRun(t.Context(), budget, "host", 1, []store.ApprovedRunItem{{Item: stored[0], Task: domain.TaskBudgetKey{Project: "batched", Task: "fixture/repo#42"}}}); err != nil {
		t.Fatal(err)
	}
	before, err := s.ReadApprovedBatchRunOccupancyBasis(t.Context(), budget.WindowID)
	if err != nil {
		t.Fatal(err)
	}
	capacity := domain.AdmissionCapacity{WindowID: budget.WindowID, HostID: "host", ObservedAt: now, ValidUntil: now.Add(time.Minute), Complete: true, MaxWorkers: 1, Occupied: 0, DurableFloor: before.DurableFloor, ReservationRevision: before.ReservationRevision, CDCSequence: before.CDCSequence, OccupancyDigest: before.OccupancyDigest}
	// This is a real fixture session row, not a provider or process.
	manual, err := s.CreateSession(t.Context(), domain.SessionRecord{
		ProjectID: "batched", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	withSeed, err := s.ReadApprovedBatchRunOccupancyBasis(t.Context(), budget.WindowID)
	if err != nil || withSeed.DurableFloor != before.DurableFloor+1 || withSeed.CDCSequence <= before.CDCSequence {
		t.Fatalf("seed basis before=%+v withSeed=%+v err=%v", before, withSeed, err)
	}
	if removed, err := s.DeleteSession(t.Context(), manual.ID); err != nil || !removed {
		t.Fatalf("manual fixture deletion: %v %v", removed, err)
	}
	after, err := s.ReadApprovedBatchRunOccupancyBasis(t.Context(), budget.WindowID)
	if err != nil || after.DurableFloor != before.DurableFloor || after.ReservationRevision != before.ReservationRevision || after.OccupancyDigest != before.OccupancyDigest || after.CDCSequence <= before.CDCSequence {
		t.Fatalf("ABA basis before=%+v after=%+v err=%v", before, after, err)
	}
	_, d, err := s.ReserveApprovedBatchRunItem(t.Context(), budget.WindowID, stored[0], capacity, true, true, false, func() time.Time { return now }, now.Add(time.Second))
	if err != nil || d.Reason != "capacity_evidence_changed" || d.Admit {
		t.Fatalf("stale automatic basis accepted: %+v %v", d, err)
	}
	capacity.CDCSequence, capacity.OccupancyDigest = after.CDCSequence, after.OccupancyDigest
	claimed, d, err := s.ReserveApprovedBatchRunItem(t.Context(), budget.WindowID, stored[0], capacity, true, true, false, func() time.Time { return now }, now.Add(time.Second))
	if err != nil || !d.Admit || !d.Charge || claimed.AttemptCount != 1 {
		t.Fatalf("fresh automatic basis: %+v %+v %v", claimed, d, err)
	}
}

func TestApprovedBatchRunFirstReceiptSurvivesReopenAndRetry(t *testing.T) {
	dir := t.TempDir()
	s, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	seedProject(t, s, "batched")
	now := batchIntakeNow
	items := batchIntakePlan("receipt-reopen", 1)
	items[0].Plan = &domain.BatchIntakePlanFacts{SpawnIssue: "fixture/repo#42"}
	stored, err := s.EnqueueBatchIntake(t.Context(), items)
	if err != nil {
		t.Fatal(err)
	}
	window := domain.NightTaskBudget{WindowID: "receipt-window", OpensAt: now.Add(-time.Hour), ClosesAt: now.Add(time.Hour), MaxUniqueTasks: 1}
	task := domain.TaskBudgetKey{Project: "batched", Task: "fixture/repo#42"}
	if err := s.OpenApprovedBatchRun(t.Context(), window, "host", 1, []store.ApprovedRunItem{{Item: stored[0], Task: task}}); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.ReadApprovedBatchRunReceipt(t.Context(), window.WindowID, stored[0].ID); err != nil || found {
		t.Fatalf("unreserved receipt found=%v err=%v", found, err)
	}

	observe := func(s *sqlite.Store, at time.Time, occupied int) domain.AdmissionCapacity {
		t.Helper()
		b, err := s.ReadApprovedBatchRunOccupancyBasis(t.Context(), window.WindowID)
		if err != nil {
			t.Fatal(err)
		}
		return domain.AdmissionCapacity{WindowID: window.WindowID, HostID: b.HostID, ObservedAt: at, ValidUntil: at.Add(time.Minute),
			Complete: true, MaxWorkers: 1, Occupied: occupied, DurableFloor: b.DurableFloor,
			ReservationRevision: b.ReservationRevision, CDCSequence: b.CDCSequence, OccupancyDigest: b.OccupancyDigest}
	}
	capacity := observe(s, now, 0)
	claim, d, err := s.ReserveApprovedBatchRunItem(t.Context(), window.WindowID, stored[0], capacity, true, true, false,
		func() time.Time { return now }, now.Add(time.Minute))
	if err != nil || !d.Admit || !d.Charge || claim.AttemptCount != 1 {
		t.Fatalf("first claim=%+v decision=%+v err=%v", claim, d, err)
	}
	receipt, ok, err := s.ReadApprovedBatchRunReceipt(t.Context(), window.WindowID, claim.ID)
	if err != nil || !ok || receipt.Task != task || receipt.SpawnClientRequestID != claim.SpawnClientRequestID ||
		receipt.FirstAttemptCount != 1 || !receipt.FirstClaimedAt.Equal(now) {
		t.Fatalf("first receipt=%+v found=%v err=%v", receipt, ok, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatal(err)
	}
	reopened, ok, err := s.ReadApprovedBatchRunReceipt(t.Context(), window.WindowID, claim.ID)
	if err != nil || !ok || reopened != receipt {
		t.Fatalf("receipt changed across reopen: %+v %+v %v", receipt, reopened, err)
	}
	// Exact old attempt release is idempotent and cannot refund the charge.
	if ok, err := s.ReleaseBatchIntakeItem(t.Context(), claim.ID, claim.AttemptCount, "verified no effect", now); err != nil || !ok {
		t.Fatalf("release=%v %v", ok, err)
	}
	if ok, err := s.ReleaseBatchIntakeItem(t.Context(), claim.ID, claim.AttemptCount, "duplicate release", now); err != nil || ok {
		t.Fatalf("duplicate release=%v %v", ok, err)
	}
	pending, ok, err := s.GetBatchIntakeItem(t.Context(), claim.ID)
	if err != nil || !ok {
		t.Fatalf("pending=%v err=%v", ok, err)
	}
	_, d, err = s.ReserveApprovedBatchRunItem(t.Context(), window.WindowID, pending, capacity, true, true, true,
		func() time.Time { return now }, now.Add(time.Minute))
	if err != nil || d.Admit || d.Reason != "capacity_evidence_changed" {
		t.Fatalf("stale capacity replay=%+v %v", d, err)
	}
	capacity = observe(s, now, 0)
	retry, d, err := s.ReserveApprovedBatchRunItem(t.Context(), window.WindowID, pending, capacity, true, true, true,
		func() time.Time { return now }, now.Add(time.Minute))
	if err != nil || !d.Admit || d.Charge || retry.AttemptCount != 2 {
		t.Fatalf("retry=%+v %+v %v", retry, d, err)
	}
	if ok, err := s.ReleaseBatchIntakeItem(t.Context(), retry.ID, claim.AttemptCount, "stale release", now); err != nil || ok {
		t.Fatalf("stale attempt released retry=%v %v", ok, err)
	}
	final, ok, err := s.ReadApprovedBatchRunReceipt(t.Context(), window.WindowID, retry.ID)
	if err != nil || !ok || final != receipt {
		t.Fatalf("receipt changed on retry: %+v %+v %v", receipt, final, err)
	}
}

func TestApprovedBatchRunClockRecheckedInsideReservation(t *testing.T) {
	s := newTestStore(t)
	seedProject(t, s, "batched")
	now := batchIntakeNow
	items := batchIntakePlan("window-expiry", 1)
	items[0].Plan = &domain.BatchIntakePlanFacts{SpawnIssue: "fixture/repo#42"}
	stored, err := s.EnqueueBatchIntake(t.Context(), items)
	if err != nil {
		t.Fatal(err)
	}
	budget := domain.NightTaskBudget{WindowID: "expiry", OpensAt: now.Add(-time.Minute), ClosesAt: now.Add(time.Minute), MaxUniqueTasks: 1}
	if err := s.OpenApprovedBatchRun(t.Context(), budget, "host", 1, []store.ApprovedRunItem{{Item: stored[0], Task: domain.TaskBudgetKey{Project: "batched", Task: "fixture/repo#42"}}}); err != nil {
		t.Fatal(err)
	}
	b, err := s.ReadApprovedBatchRunOccupancyBasis(t.Context(), budget.WindowID)
	if err != nil {
		t.Fatal(err)
	}
	capacity := domain.AdmissionCapacity{WindowID: budget.WindowID, HostID: b.HostID, ObservedAt: now, ValidUntil: now.Add(time.Minute),
		Complete: true, MaxWorkers: 1, Occupied: 0, DurableFloor: b.DurableFloor, ReservationRevision: b.ReservationRevision, CDCSequence: b.CDCSequence, OccupancyDigest: b.OccupancyDigest}
	// Inject the time at actual reservation, after the previously observed
	// capacity and approved window have expired. No claim/charge may commit.
	calls := 0
	_, d, err := s.ReserveApprovedBatchRunItem(t.Context(), budget.WindowID, stored[0], capacity, true, true, false,
		func() time.Time { calls++; return budget.ClosesAt }, budget.ClosesAt)
	if err != nil || d.Admit || calls != 1 {
		t.Fatalf("expired clock decision=%+v calls=%d err=%v", d, calls, err)
	}
	after, ok, err := s.GetBatchIntakeItem(t.Context(), stored[0].ID)
	if err != nil || !ok || after.AttemptCount != 0 || after.Status != domain.BatchIntakePending {
		t.Fatalf("expired claim mutated item=%+v %v", after, err)
	}
	if _, found, err := s.ReadApprovedBatchRunReceipt(t.Context(), budget.WindowID, stored[0].ID); err != nil || found {
		t.Fatalf("expired receipt found=%v %v", found, err)
	}
}

func TestApprovedBatchRunOccupancyMembershipExactFloor(t *testing.T) {
	s := newTestStore(t)
	seedProject(t, s, "batched")
	now := batchIntakeNow
	items := batchIntakePlan("members-fixture", 1)
	items[0].Plan = &domain.BatchIntakePlanFacts{SpawnIssue: "fixture/repo#42"}
	stored, err := s.EnqueueBatchIntake(t.Context(), items)
	if err != nil {
		t.Fatal(err)
	}
	window := domain.NightTaskBudget{WindowID: "members", OpensAt: now.Add(-time.Hour), ClosesAt: now.Add(time.Hour), MaxUniqueTasks: 1}
	if err := s.OpenApprovedBatchRun(t.Context(), window, "host", 8, []store.ApprovedRunItem{{Item: stored[0], Task: domain.TaskBudgetKey{Project: "batched", Task: "fixture/repo#42"}}}); err != nil {
		t.Fatal(err)
	}
	read := func(workers []domain.AdmissionWorkerMember, claims []string) domain.AdmissionObservationBasis {
		t.Helper()
		m, err := s.ReadApprovedBatchRunOccupancyMembership(t.Context(), window.WindowID)
		if err != nil {
			t.Fatal(err)
		}
		b, err := s.ReadApprovedBatchRunOccupancyBasis(t.Context(), window.WindowID)
		if err != nil || b != m.Basis || b.DurableFloor != len(workers)+len(claims) ||
			m.Workers == nil || m.UnlinkedClaims == nil || !slices.Equal(m.Workers, workers) || !slices.Equal(m.UnlinkedClaims, claims) {
			t.Fatalf("membership=%+v basis=%+v want workers=%+v claims=%v err=%v", m, b, workers, claims, err)
		}
		return b
	}
	read([]domain.AdmissionWorkerMember{}, []string{})
	create := func(kind domain.SessionKind, mode domain.SessionMode, meta domain.SessionMetadata, terminated bool, request string) domain.SessionRecord {
		t.Helper()
		rec, err := s.CreateSession(t.Context(), domain.SessionRecord{
			ProjectID: "batched", Kind: kind, Harness: domain.HarnessClaudeCode, Mode: mode,
			Metadata: meta, IsTerminated: terminated, ClientRequestID: request,
			Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: now},
			CreatedAt: now, UpdatedAt: now,
		})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}
	// The two runtime modes use different generation fields. Stale data
	// belonging to another mode must not replace the current generation.
	tui := create(domain.KindWorker, domain.SessionModeTUI, domain.SessionMetadata{RuntimeLaunchID: "terminal-1", ControllerGeneration: "foreign-mode"}, false, "")
	chat := create(domain.KindWorker, domain.SessionModeChat, domain.SessionMetadata{ControllerGeneration: "chat-1", RuntimeLaunchID: "foreign-mode"}, false, "")
	seed := create(domain.KindWorker, domain.SessionModeTUI, domain.SessionMetadata{}, false, "")
	create(domain.KindWorker, domain.SessionModeTUI, domain.SessionMetadata{RuntimeLaunchID: "stopped"}, true, "")
	create(domain.KindOrchestrator, domain.SessionModeTUI, domain.SessionMetadata{RuntimeLaunchID: "orchestrator"}, false, "")
	workers := []domain.AdmissionWorkerMember{
		{ID: string(tui.ID), Generation: "tui:terminal-1"},
		{ID: string(chat.ID), Generation: "chat:chat-1"},
		{ID: string(seed.ID)},
	}
	b := read(workers, []string{})
	capacity := domain.AdmissionCapacity{WindowID: window.WindowID, HostID: b.HostID, ObservedAt: now, ValidUntil: now.Add(time.Minute),
		Complete: true, MaxWorkers: 8, Occupied: b.DurableFloor, DurableFloor: b.DurableFloor,
		ReservationRevision: b.ReservationRevision, CDCSequence: b.CDCSequence, OccupancyDigest: b.OccupancyDigest}
	claim, d, err := s.ReserveApprovedBatchRunItem(t.Context(), window.WindowID, stored[0], capacity, true, true, false,
		func() time.Time { return now }, now.Add(time.Second))
	if err != nil || !d.Admit {
		t.Fatalf("claim=%+v decision=%+v err=%v", claim, d, err)
	}
	read(workers, []string{string(claim.ID)})
	// An unlinked claim and its newly committed seed remain separate in the
	// conservative floor until the existing exact attempt link is durable.
	launched := create(domain.KindWorker, domain.SessionModeTUI, domain.SessionMetadata{RuntimeLaunchID: "batch-1"}, false, claim.SpawnClientRequestID)
	workers = append(workers, domain.AdmissionWorkerMember{ID: string(launched.ID), Generation: "tui:batch-1"})
	read(workers, []string{string(claim.ID)})
	if linked, err := s.MarkBatchIntakeItemStarted(t.Context(), claim.ID, claim.AttemptCount, launched.ID, now); err != nil || !linked {
		t.Fatalf("link %v %v", linked, err)
	}
	read(workers, []string{})
}
