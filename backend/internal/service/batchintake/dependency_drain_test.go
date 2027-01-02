package batchintake

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type dependencyDrainStore struct {
	*dependencyFixtureStore
	next domain.BatchIntakeItem
}

func (f *dependencyDrainStore) ListClaimedBatchIntakeItemsWithSession(context.Context) ([]domain.BatchIntakeItem, error) {
	if f.next.Status == domain.BatchIntakeClaimed && f.next.SessionID != nil {
		return []domain.BatchIntakeItem{f.next}, nil
	}
	return nil, nil
}
func (f *dependencyDrainStore) ClaimNextBatchIntakeItemIfIdle(_ context.Context, now, lease time.Time, skipped ...domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error) {
	if f.next.Status != domain.BatchIntakePending || slices.Contains(skipped, f.next.ID) {
		return domain.BatchIntakeItem{}, false, nil
	}
	priorReceipt := f.next.ErrorMessage
	f.next.ErrorMessage = ""
	f.next.Status = domain.BatchIntakeClaimed
	f.next.AttemptCount++
	f.next.ClaimedAt, f.next.LeaseExpiresAt = &now, &lease
	claimed := f.next
	claimed.ErrorMessage = priorReceipt
	return claimed, true, nil
}
func (f *dependencyDrainStore) ReleaseBatchIntakeItem(_ context.Context, id domain.BatchIntakeItemID, attempt int64, reason string, _ time.Time) (bool, error) {
	if f.next.ID != id || f.next.AttemptCount != attempt || f.next.Status != domain.BatchIntakeClaimed {
		return false, nil
	}
	f.next.Status = domain.BatchIntakePending
	f.next.ClaimedAt, f.next.LeaseExpiresAt = nil, nil
	f.next.ErrorMessage = reason
	return true, nil
}
func (f *dependencyDrainStore) MarkBatchIntakeItemStarted(_ context.Context, id domain.BatchIntakeItemID, attempt int64, sessionID domain.SessionID, _ time.Time) (bool, error) {
	if f.next.ID != id || f.next.AttemptCount != attempt || f.next.Status != domain.BatchIntakeClaimed {
		return false, nil
	}
	f.next.SessionID = &sessionID
	return true, nil
}
func (f *dependencyDrainStore) ListReportsBySession(ctx context.Context, id domain.SessionID) ([]domain.ReportRecord, error) {
	if id == "worker-B" {
		return nil, nil
	}
	return f.dependencyFixtureStore.ListReportsBySession(ctx, id)
}
func (f *dependencyDrainStore) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	if id == "worker-B" {
		return domain.SessionRecord{ID: id, ProjectID: f.next.ProjectID, Kind: domain.KindWorker}, true, nil
	}
	return f.dependencyFixtureStore.GetSession(ctx, id)
}

type dependencyFixtureSpawner struct {
	starts int
}

func (f *dependencyFixtureSpawner) Spawn(_ context.Context, _ ports.SpawnConfig) (domain.Session, int, int, error) {
	f.starts++
	return domain.Session{ID: "worker-B"}, 1, 0, nil
}

func TestDependencyDrainStartsSuccessorOnlyOnceAfterAuthoritativeMerge(t *testing.T) {
	f, next := dependencyFixture()
	next.Status = domain.BatchIntakePending
	next.SpawnClientRequestID = "request-B"
	next.Prompt = "Fixture B"
	store := &dependencyDrainStore{dependencyFixtureStore: f, next: next}
	spawner := &dependencyFixtureSpawner{}
	s := &Service{store: store, spawner: spawner}
	f.pr.Merged = false
	f.pr.ProviderState = "OPEN"
	s.drainPass(t.Context())
	if spawner.starts != 0 || store.next.Status != domain.BatchIntakePending {
		t.Fatal("Done/open PR dispatched dependent")
	}
	f.pr.Merged = true
	f.pr.ProviderState = "MERGED"
	s.drainPass(t.Context())
	s.drainPass(t.Context())
	if spawner.starts != 1 || store.next.SessionID == nil || *store.next.SessionID != "worker-B" {
		t.Fatal("merged predecessor failed to dispatch exactly once")
	}
}
