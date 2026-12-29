package batchintake_test

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	batchintake "github.com/aoagents/agent-orchestrator/backend/internal/service/batchintake"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// fakeSpawner is the deterministic local launcher: it records every spawn
// request, creates a real session row so the durable session link satisfies
// foreign keys, and refuses per client request id on demand.
type fakeSpawner struct {
	store *sqlite.Store
	mu    sync.Mutex

	spawned []ports.SpawnConfig
	refuse  map[string]error

	inFlight  atomic.Int64
	maxInFlt  atomic.Int64
	sessionNo atomic.Int64
}

func (f *fakeSpawner) Spawn(ctx context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	current := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		max := f.maxInFlt.Load()
		if current <= max || f.maxInFlt.CompareAndSwap(max, current) {
			break
		}
	}
	f.mu.Lock()
	f.spawned = append(f.spawned, cfg)
	if err, refused := f.refuse[cfg.ClientRequestID]; refused {
		f.mu.Unlock()
		return domain.Session{}, 0, 0, err
	}
	f.mu.Unlock()
	now := time.Now().UTC().Truncate(time.Second)
	created, err := f.store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: cfg.ProjectID,
		Kind:      cfg.Kind,
		Harness:   domain.HarnessClaudeCode,
		Activity:  domain.Activity{State: domain.ActivityActive, LastActivityAt: now},
		Metadata:  domain.SessionMetadata{Branch: "feat/batch", WorkspacePath: "/ws"},
		CreatedAt: now,
		UpdatedAt: now,
	})
	if err != nil {
		return domain.Session{}, 0, 0, err
	}
	f.sessionNo.Add(1)
	return domain.Session{ID: created.ID}, 1, 0, nil
}

func (f *fakeSpawner) spawns() []ports.SpawnConfig {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ports.SpawnConfig, len(f.spawned))
	copy(out, f.spawned)
	return out
}

func newTestService(t *testing.T) (*sqlite.Store, *batchintake.Service, *fakeSpawner, context.CancelFunc) {
	t.Helper()
	store := sqlitetest.MustOpen(t)
	seed := func(id string) {
		t.Helper()
		if err := store.UpsertProject(context.Background(), domain.ProjectRecord{
			ID: id, Path: "/tmp/" + id, RegisteredAt: time.Now().UTC().Truncate(time.Second),
		}); err != nil {
			t.Fatalf("seed project %s: %v", id, err)
		}
	}
	seed("batched")
	spawner := &fakeSpawner{store: store}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	svc := batchintake.New(ctx, batchintake.Deps{Store: store, Spawner: spawner})
	return store, svc, spawner, cancel
}

func plan(batch string, count int) []domain.BatchIntakeItem {
	items := make([]domain.BatchIntakeItem, 0, count)
	for i := 1; i <= count; i++ {
		n := strconv.Itoa(i)
		items = append(items, domain.BatchIntakeItem{
			ID:                   domain.BatchIntakeItemID(batch + "-item-" + n),
			ProjectID:            "batched",
			SpawnClientRequestID: batch + ":item-" + n,
			Prompt:               "Do task " + n,
			Status:               domain.BatchIntakePending,
		})
	}
	return items
}

func waitForRollup(t *testing.T, svc *batchintake.Service, batchID string, want domain.BatchIntakeRollup) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items, err := svc.Status(context.Background(), batchID)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if rollupOf(items) == want {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	items, _ := svc.Status(context.Background(), batchID)
	t.Fatalf("rollup did not reach %+v in time; got %+v items=%#v", want, rollupOf(items), items)
}

func rollupOf(items []domain.BatchIntakeItem) domain.BatchIntakeRollup {
	var rollup domain.BatchIntakeRollup
	for _, item := range items {
		switch item.Status {
		case domain.BatchIntakePending:
			rollup.Pending++
		case domain.BatchIntakeClaimed:
			rollup.Claimed++
		case domain.BatchIntakeDone:
			rollup.Done++
		case domain.BatchIntakeFailed:
			rollup.Failed++
		}
	}
	return rollup
}

// The entry must acknowledge the plan from durable storage and drain it one
// dispatch at a time: every item spawns exactly once under its own client
// request id, and overlapping spawns never exceed one.
func TestBatchIntakeEntryDrainsQueueEndToEnd(t *testing.T) {
	_, svc, spawner, _ := newTestService(t)
	ctx := context.Background()

	stored, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 3))
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if len(stored) != 3 || stored[0].ID != "batch-1-item-1" || stored[0].Status != domain.BatchIntakePending {
		t.Fatalf("ack rows = %#v", stored)
	}
	waitForRollup(t, svc, "batch-1", domain.BatchIntakeRollup{Done: 3})

	spawned := spawner.spawns()
	if len(spawned) != 3 {
		t.Fatalf("spawned %d times, want 3", len(spawned))
	}
	for i, cfg := range spawned {
		if cfg.ClientRequestID != stored[i].SpawnClientRequestID {
			t.Fatalf("spawn %d client request = %q, want %q", i, cfg.ClientRequestID, stored[i].SpawnClientRequestID)
		}
		if cfg.Prompt != stored[i].Prompt {
			t.Fatalf("spawn %d prompt = %q, want %q", i, cfg.Prompt, stored[i].Prompt)
		}
	}
	if spawner.maxInFlt.Load() > 1 {
		t.Fatalf("drain spawned %d items concurrently; the queue must run one dispatch at a time", spawner.maxInFlt.Load())
	}
}

// A re-submitted plan must resolve to the existing durable rows instead of
// creating a second queue entry: acceptance is idempotent by client request.
func TestBatchIntakeReplayIsIdempotent(t *testing.T) {
	_, svc, spawner, _ := newTestService(t)
	ctx := context.Background()

	first, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 3))
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForRollup(t, svc, "batch-1", domain.BatchIntakeRollup{Done: 3})
	replay, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 3))
	if err != nil {
		t.Fatalf("replay Enqueue: %v", err)
	}
	for i, item := range replay {
		if item.ID != first[i].ID {
			t.Fatalf("replay row %d = %q, want existing %q", i, item.ID, first[i].ID)
		}
	}
	if got := len(spawner.spawns()); got != 3 {
		t.Fatalf("replay spawned %d more sessions, want none beyond the first 3", got)
	}
}

// A dispatch the daemon never recorded must not duplicate a worker: after a
// restart the orphaned claim is released, re-claimed, and its re-spawn is
// answered by the durable client request id.
func TestBatchIntakeRestartRecoverDoesNotDuplicate(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	ctx := context.Background()
	if _, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 2)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForRollup(t, svc, "batch-1", domain.BatchIntakeRollup{Done: 2})

	orphan := plan("batch-1", 3)[2]
	orphan.BatchID = "batch-1"
	now := time.Now().UTC()
	orphan.CreatedAt, orphan.UpdatedAt = now, now
	if _, err := store.EnqueueBatchIntake(ctx, []domain.BatchIntakeItem{orphan}); err != nil {
		t.Fatalf("seed orphan row: %v", err)
	}
	item, ok, err := store.ClaimNextBatchIntakeItem(ctx, time.Now().UTC(), time.Now().UTC().Add(2*time.Minute))
	if err != nil || !ok || item.ID != orphan.ID {
		t.Fatalf("seed orphan claim: ok=%v id=%s err=%v", ok, item.ID, err)
	}
	spawner.mu.Lock()
	spawner.spawned = nil
	spawner.mu.Unlock()

	restarted := batchintake.New(ctx, batchintake.Deps{Store: store, Spawner: spawner})
	restarted.Recover(ctx)
	waitForRollup(t, restarted, "batch-1", domain.BatchIntakeRollup{Done: 3})

	got, _, err := store.GetBatchIntakeItem(ctx, item.ID)
	if err != nil || got.Status != domain.BatchIntakeDone || got.SessionID == nil || got.AttemptCount < 2 {
		t.Fatalf("recovered item = %#v err=%v", got, err)
	}
	seen := map[string]bool{}
	for _, cfg := range spawner.spawns() {
		if seen[cfg.ClientRequestID] {
			t.Fatalf("duplicate spawn of %q after recover", cfg.ClientRequestID)
		}
		seen[cfg.ClientRequestID] = true
	}
}

// A transient refusal must release its item back to pending and stop the pass
// instead of spinning; the next kick retries and completes it.
func TestBatchIntakeTransientRefusalStopsPassAndRetries(t *testing.T) {
	_, svc, spawner, _ := newTestService(t)
	ctx := context.Background()
	refusal := errors.New("worktree gate busy")
	spawner.refuse = map[string]error{"batch-1:item-1": refusal}

	if _, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 2)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForRollup(t, svc, "batch-1", domain.BatchIntakeRollup{Pending: 2})
	items, err := svc.Status(ctx, "batch-1")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if items[0].ID != "batch-1-item-1" || items[0].ErrorMessage == "" {
		t.Fatalf("refused item = %#v, want released with a recorded reason", items[0])
	}

	spawner.mu.Lock()
	spawner.refuse = nil
	spawner.mu.Unlock()
	svc.Kick()
	waitForRollup(t, svc, "batch-1", domain.BatchIntakeRollup{Done: 2})
}

// A permanent refusal fails only its own item; unrelated items still complete
// and the failed row carries the terminal reason.
func TestBatchIntakePermanentRefusalFailsOnlyItsItem(t *testing.T) {
	_, svc, spawner, _ := newTestService(t)
	ctx := context.Background()
	spawner.refuse = map[string]error{
		"batch-1:item-2": apierr.Invalid("spawn_invalid", "unknown harness", nil),
	}

	if _, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 3)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForRollup(t, svc, "batch-1", domain.BatchIntakeRollup{Done: 2, Failed: 1})

	items, err := svc.Status(ctx, "batch-1")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	failed := items[1]
	if failed.ID != "batch-1-item-2" || failed.Status != domain.BatchIntakeFailed || failed.ErrorMessage == "" {
		t.Fatalf("failed item = %#v", failed)
	}
	if items[0].Status != domain.BatchIntakeDone || items[2].Status != domain.BatchIntakeDone {
		t.Fatalf("unrelated items = %s/%s, want done/done", items[0].Status, items[2].Status)
	}
}
