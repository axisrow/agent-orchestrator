package batchintake

import (
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func seedAdmission(t *testing.T, store *sqlite.Store, now time.Time, items []domain.BatchIntakeItem) {
	t.Helper()
	if err := store.UpsertProject(t.Context(), domain.ProjectRecord{ID: "demo", Path: "/demo", RegisteredAt: now}); err != nil {
		t.Fatal(err)
	}
	for i := range items {
		item := &items[i]
		item.ProjectID = "demo"
		item.BatchID = "batch"
		item.SpawnClientRequestID = string(item.ID)
		item.Prompt = "Synthetic task"
		item.CreatedAt = now.Add(time.Duration(i-len(items)) * time.Minute)
		item.UpdatedAt = item.CreatedAt
	}
	if _, err := store.EnqueueBatchIntake(t.Context(), items); err != nil {
		t.Fatal(err)
	}
}

func TestReserveAdmissionSurvivesReopen(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Unix(10000, 0).UTC()
	var items []domain.BatchIntakeItem
	for i := range 19 {
		items = append(items, pendingItem(fmt.Sprintf("coord-%02d", i), "glm"))
	}
	items = append(items, pendingItem("qa", "glm"))
	seedAdmission(t, store, now, items)
	timing := map[domain.BatchIntakeItemID]BatchTiming{"qa": {Deadline: now.Add(time.Hour), Remaining: 50 * time.Minute}}
	slots := map[BatchResource]int{{"glm", "test"}: 10}

	// No loop, spawner or recovery kick. Both contenders see the same capacity.
	s := &Service{store: store}
	type result struct {
		item domain.BatchIntakeItem
		ok   bool
		err  error
	}
	results := make(chan result, 2)
	for range 2 {
		go func() {
			item, ok, err := s.ReserveAdmission(ctx, "batch", now, timing, slots)
			results <- result{item, ok, err}
		}()
	}
	first, second := <-results, <-results
	if first.err != nil || second.err != nil || first.ok == second.ok {
		t.Fatalf("expected exactly one reservation, got %+v and %+v", first, second)
	}
	if !first.ok {
		first = second
	}
	if first.item.ID != "qa" || first.item.AttemptCount != 1 || first.item.Status != domain.BatchIntakeClaimed {
		t.Fatalf("backlog displaced QA: %+v", first.item)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatal(err)
	}
	store = reopened
	s = &Service{store: store}
	later := now.Add(time.Hour)
	if item, ok, err := s.ReserveAdmission(ctx, "batch", later, timing, slots); err != nil || ok {
		t.Fatalf("expired lease reissued or slot double-booked: %+v %v", item, err)
	}
	held, ok, err := store.GetBatchIntakeItem(ctx, "qa")
	if err != nil || !ok || held.Status != domain.BatchIntakeClaimed || held.LeaseExpiresAt == nil || !held.LeaseExpiresAt.Equal(now.Add(spawnLease)) {
		t.Fatalf("reopened claim: %+v %v", held, err)
	}
	if released, err := store.ReleaseBatchIntakeItem(ctx, "qa", first.item.AttemptCount, "confirmed no spawn", later); err != nil || !released {
		t.Fatalf("release: %v %v", released, err)
	}
	retry, ok, err := s.ReserveAdmission(ctx, "batch", later, timing, slots)
	if err != nil || !ok || retry.ID != "qa" || retry.AttemptCount != 2 {
		t.Fatalf("retry: %+v %v", retry, err)
	}
	if released, err := store.ReleaseBatchIntakeItem(ctx, "qa", first.item.AttemptCount, "stale", later); err != nil || released {
		t.Fatalf("stale release: %v %v", released, err)
	}
}

func TestReserveAdmissionSkipsBlockedPool(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	s := &Service{store: store}
	ctx := t.Context()
	now := time.Unix(10000, 0).UTC()
	qa := pendingItem("qa", "glm")
	qa.Plan.Needs = []domain.TaskDependency{{TaskID: "missing", Requires: domain.CriterionPRMerged}}
	seedAdmission(t, store, now, []domain.BatchIntakeItem{pendingItem("coord", "glm"), qa, pendingItem("local", "offline")})
	timing := map[domain.BatchIntakeItemID]BatchTiming{"qa": {Deadline: now.Add(time.Hour)}}
	slots := map[BatchResource]int{{"glm", "test"}: 1}
	if item, ok, err := s.ReserveAdmission(ctx, "batch", now, timing, slots); err != nil || ok {
		t.Fatalf("used protected slot: %+v %v", item, err)
	}
	slots[BatchResource{"offline", "test"}] = 1
	item, ok, err := s.ReserveAdmission(ctx, "batch", now, timing, slots)
	if err != nil || !ok || item.ID != "local" {
		t.Fatalf("independent claim: %+v %v", item, err)
	}
	for _, id := range []domain.BatchIntakeItemID{"coord", "qa"} {
		row, ok, err := store.GetBatchIntakeItem(ctx, id)
		if err != nil || !ok || row.Status != domain.BatchIntakePending || row.AttemptCount != 0 {
			t.Fatalf("unexpected dispatch attempt: %+v %v", row, err)
		}
	}
}

func TestReserveAdmissionRejectsOutOfScopeSelection(t *testing.T) {
	store := sqlitetest.MustOpen(t)
	ctx := t.Context()
	now := time.Unix(10000, 0).UTC()
	legacy := pendingItem("legacy", "glm")
	legacy.Plan = nil
	seedAdmission(t, store, now, []domain.BatchIntakeItem{legacy, pendingItem("qa", "glm")})
	_, ok, err := store.ReserveBatchIntakeItem(ctx, "batch", now, now.Add(spawnLease), func(rows []domain.BatchIntakeItem) domain.BatchIntakeItemID {
		if len(rows) != 1 || rows[0].ID != "qa" {
			t.Fatalf("unexpected candidates: %+v", rows)
		}
		return legacy.ID
	})
	if ok || err == nil {
		t.Fatalf("accepted item without plan: ok=%v err=%v", ok, err)
	}
	if archived, err := store.ArchiveProject(ctx, "demo", now); err != nil || !archived {
		t.Fatalf("archive: %v %v", archived, err)
	}
	s := &Service{store: store}
	slots := map[BatchResource]int{{"glm", "test"}: 1}
	if item, ok, err := s.ReserveAdmission(ctx, "batch", now, nil, slots); err != nil || ok {
		t.Fatalf("archived project claim: %+v %v", item, err)
	}
	rows, err := store.ListBatchIntakeItems(ctx, "batch")
	if err != nil || len(rows) != 2 {
		t.Fatalf("batch rows: %+v %v", rows, err)
	}
	for _, row := range rows {
		if row.Status != domain.BatchIntakePending || row.AttemptCount != 0 {
			t.Fatalf("invalid selection mutated row: %+v", row)
		}
	}
}
