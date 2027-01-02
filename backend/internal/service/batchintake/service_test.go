package batchintake_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	batchintake "github.com/aoagents/agent-orchestrator/backend/internal/service/batchintake"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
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
		peak := f.maxInFlt.Load()
		if current <= peak || f.maxInFlt.CompareAndSwap(peak, current) {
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

// newTestReportService wires the real report service over the same temporary
// store, with the production-shaped signal: a persisted done report wakes the
// intake drain through OnCreated, never a manual kick from the test.
func newTestReportService(t *testing.T, store *sqlite.Store, svc *batchintake.Service) *reportsvc.Service {
	t.Helper()
	return reportsvc.New(reportsvc.Deps{Store: store, OnCreated: func(rec domain.ReportRecord) {
		if rec.State == domain.ReportDone {
			svc.Kick()
		}
	}})
}

func reportDone(t *testing.T, reports *reportsvc.Service, sessionID domain.SessionID) {
	t.Helper()
	if _, err := reports.Create(context.Background(), reportsvc.CreateInput{
		SessionID: sessionID, State: domain.ReportDone, Note: "finished",
	}); err != nil {
		t.Fatalf("report done for %s: %v", sessionID, err)
	}
}

// drainToCompletion persists a done report for every running session and lets
// the OnCreated signal wake the drain until the batch reaches the wanted
// derived counts.
func drainToCompletion(t *testing.T, svc *batchintake.Service, reports *reportsvc.Service, batchID string, want domain.BatchIntakeRollup) {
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
		for _, item := range items {
			if item.Status == domain.BatchIntakeClaimed && item.SessionID != nil {
				reportDone(t, reports, *item.SessionID)
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	items, _ := svc.Status(context.Background(), batchID)
	t.Fatalf("batch did not reach %+v in time; got %+v items=%#v", want, rollupOf(items), items)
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

func mustSessionID(t *testing.T, svc *batchintake.Service, batchID, itemID string) *domain.SessionID {
	t.Helper()
	items, err := svc.Status(context.Background(), batchID)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	for _, item := range items {
		if string(item.ID) == itemID && item.SessionID != nil {
			return item.SessionID
		}
	}
	t.Fatalf("item %s has no linked session; items=%#v", itemID, items)
	return nil
}

// waitForLinkedClaim waits until the single running claim durably holds its
// linked session: claimed alone is an intermediate dispatch state between
// claim and the durable link, not a settled slot, so tests must never assert
// on it.
func waitForLinkedClaim(t *testing.T, svc *batchintake.Service, batchID string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		items, err := svc.Status(context.Background(), batchID)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		linked := 0
		for _, item := range items {
			if item.Status == domain.BatchIntakeClaimed && item.SessionID != nil {
				linked++
			}
		}
		if linked == 1 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	items, _ := svc.Status(context.Background(), batchID)
	t.Fatalf("no durably linked running claim in time; items=%#v", items)
}

// The entry must acknowledge the plan from durable storage and drain it one
// dispatch at a time: every item spawns exactly once under its own client
// request id, and overlapping spawns never exceed one.
func TestBatchIntakeEntryDrainsQueueEndToEnd(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	reports := newTestReportService(t, store, svc)
	ctx := context.Background()

	stored, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 3))
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	if len(stored) != 3 || stored[0].ID != "batch-1-item-1" || stored[0].Status != domain.BatchIntakePending {
		t.Fatalf("ack rows = %#v", stored)
	}
	drainToCompletion(t, svc, reports, "batch-1", domain.BatchIntakeRollup{Done: 3})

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
	store, svc, spawner, _ := newTestService(t)
	reports := newTestReportService(t, store, svc)
	ctx := context.Background()

	first, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 3))
	if err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainToCompletion(t, svc, reports, "batch-1", domain.BatchIntakeRollup{Done: 3})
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

// An acknowledgement claim orphaned by a daemon restart — claimed with no
// session yet — must be released, re-claimed, and re-dispatched under the same
// client request id without ever reporting done or duplicating a worker.
func TestBatchIntakeRestartRecoverDoesNotDuplicate(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	reports := newTestReportService(t, store, svc)
	ctx := context.Background()
	if _, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 1)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainToCompletion(t, svc, reports, "batch-1", domain.BatchIntakeRollup{Done: 1})

	orphan := plan("batch-2", 1)[0]
	orphan.BatchID = "batch-2"
	now := time.Now().UTC()
	orphan.CreatedAt, orphan.UpdatedAt = now, now
	if _, err := store.EnqueueBatchIntake(ctx, []domain.BatchIntakeItem{orphan}); err != nil {
		t.Fatalf("seed orphan row: %v", err)
	}
	item, ok, err := store.ClaimNextBatchIntakeItem(ctx, now, now.Add(2*time.Minute))
	if err != nil || !ok || item.ID != orphan.ID {
		t.Fatalf("seed orphan claim: ok=%v id=%s err=%v", ok, item.ID, err)
	}
	spawner.mu.Lock()
	spawner.spawned = nil
	spawner.mu.Unlock()

	restarted := batchintake.New(ctx, batchintake.Deps{Store: store, Spawner: spawner})
	restarted.Recover(ctx)
	waitForRollup(t, restarted, "batch-2", domain.BatchIntakeRollup{Claimed: 1})
	waitForLinkedClaim(t, restarted, "batch-2")
	if got := len(spawner.spawns()); got != 1 {
		t.Fatalf("recover produced %d spawns, want exactly the one re-dispatch", got)
	}

	restartedReports := newTestReportService(t, store, restarted)
	reportDone(t, restartedReports, *mustSessionID(t, restarted, "batch-2", string(orphan.ID)))
	drainToCompletion(t, restarted, restartedReports, "batch-2", domain.BatchIntakeRollup{Done: 1})
	got, _, err := store.GetBatchIntakeItem(ctx, item.ID)
	if err != nil || got.Status != domain.BatchIntakeDone || got.SessionID == nil || got.AttemptCount < 2 {
		t.Fatalf("recovered item = %#v err=%v", got, err)
	}
	if got := len(spawner.spawns()); got != 1 {
		t.Fatalf("duplicate spawn after recover: %d spawns of %q", got, orphan.SpawnClientRequestID)
	}
}

// A transient refusal must release its item back to pending and stop the pass
// instead of spinning; the next kick retries and completes it.
func TestBatchIntakeTransientRefusalStopsPassAndRetries(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	reports := newTestReportService(t, store, svc)
	ctx := context.Background()
	refusal := errors.New("worktree gate busy: Do task 1 synthetic-private-detail")
	spawner.refuse = map[string]error{"batch-1:item-1": refusal}

	if _, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 2)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var items []domain.BatchIntakeItem
	var err error
	for {
		items, err = svc.Status(ctx, "batch-1")
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		if len(items) == 2 && items[0].ID == "batch-1-item-1" && items[0].ErrorMessage != "" && items[0].AttemptCount >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("refused item was never released with a recorded reason; items=%#v", items)
		}
		time.Sleep(20 * time.Millisecond)
	}
	assertSafeSpawnDiagnostic(t, svc, items[0])
	if items[1].ID != "batch-1-item-2" || items[1].Status != domain.BatchIntakePending {
		t.Fatalf("second item disturbed by the refusal: %#v", items[1])
	}

	spawner.mu.Lock()
	spawner.refuse = nil
	spawner.mu.Unlock()
	svc.Kick()
	drainToCompletion(t, svc, reports, "batch-1", domain.BatchIntakeRollup{Done: 2})
}

// A permanent refusal fails only its own item; unrelated items still complete
// and the failed row carries the terminal reason.
func TestBatchIntakePermanentRefusalFailsOnlyItsItem(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	reports := newTestReportService(t, store, svc)
	ctx := context.Background()
	spawner.refuse = map[string]error{
		"batch-1:item-2": apierr.Invalid("spawn_invalid", "unknown harness: Do task 2 synthetic-private-detail", nil),
	}

	if _, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 3)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	drainToCompletion(t, svc, reports, "batch-1", domain.BatchIntakeRollup{Done: 2, Failed: 1})

	items, err := svc.Status(ctx, "batch-1")
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	failed := items[1]
	assertSafeSpawnDiagnostic(t, svc, failed)
	if failed.ID != "batch-1-item-2" || failed.Status != domain.BatchIntakeFailed || failed.ErrorMessage == "" {
		t.Fatalf("failed item = %#v", failed)
	}
	if items[0].Status != domain.BatchIntakeDone || items[2].Status != domain.BatchIntakeDone {
		t.Fatalf("unrelated items = %s/%s, want done/done", items[0].Status, items[2].Status)
	}
}

func TestBatchIntakeSafeDiagnosticsAfterReopen(t *testing.T) {
	const marker = "synthetic-launcher-marker"
	const body = `{"batchId":"retry","projectId":"batched","items":[
		{"spawnClientRequestId":"invalid","prompt":"Do task 1"},
		{"spawnClientRequestId":"missing","prompt":"Do task 2"},
		{"spawnClientRequestId":"limited","prompt":"Do task 3"}
	]}`
	dir := t.TempDir()
	store := sqlitetest.MustOpenAt(t, dir)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := store.UpsertProject(ctx, domain.ProjectRecord{
		ID: "batched", Path: dir, RegisteredAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	spawner := &fakeSpawner{store: store, refuse: map[string]error{
		"invalid": apierr.Invalid("invalid", "Do task 1 "+marker, nil),
		"missing": apierr.NotFound("missing", "Do task 2 "+marker),
		"limited": apierr.TooManyRequests("limit", "Do task 3 "+marker),
	}}
	svc := batchintake.New(ctx, batchintake.Deps{Store: store, Spawner: spawner})
	if res := postBatch(t, svc, body); res.Code != http.StatusAccepted {
		t.Fatalf("enqueue status = %d", res.Code)
	}
	// Pending alone can precede the attempt. Wait for the actual release.
	for {
		item, ok, err := store.GetBatchIntakeItemByClientRequest(ctx, "limited")
		if err != nil || !ok {
			t.Fatalf("read limited item: ok=%v err=%v", ok, err)
		}
		if item.Status == domain.BatchIntakePending && item.ErrorMessage != "" {
			break
		}
		if item.Status == domain.BatchIntakeFailed {
			t.Fatal("rate limit became a permanent failure")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	// Keep the drain stopped so replay cannot overwrite the first attempt.
	reader := batchintake.New(ctx, batchintake.Deps{Store: reopened})
	rows, err := reopened.ListBatchIntakeItems(t.Context(), "retry")
	if err != nil || len(rows) != 3 {
		t.Fatalf("reopened rows = %d, err=%v", len(rows), err)
	}
	for i, want := range []domain.BatchIntakeStatus{domain.BatchIntakeFailed, domain.BatchIntakeFailed, domain.BatchIntakePending} {
		item := rows[i]
		if item.Status != want || item.AttemptCount != 1 {
			t.Errorf("item %d status=%s attempts=%d", i, item.Status, item.AttemptCount)
		}
		if item.ErrorMessage == "" || strings.Contains(item.ErrorMessage, marker) || strings.Contains(item.ErrorMessage, "Do task") {
			t.Errorf("item %d missing safe persisted diagnostic", i)
		}
	}
	if !strings.Contains(rows[2].ErrorMessage, "rate limited") {
		t.Error("rate limit reason lost after reopen")
	}
	check := func(name string, res *httptest.ResponseRecorder, code int) {
		t.Helper()
		var ack controllers.BatchIntakeResponse
		if res.Code != code || json.Unmarshal(res.Body.Bytes(), &ack) != nil || len(ack.Items) != len(rows) ||
			strings.Contains(res.Body.String(), marker) || strings.Contains(res.Body.String(), "Do task") {
			t.Errorf("%s response invalid or contains launcher text", name)
			return
		}
		for i, item := range ack.Items {
			if item.ID != string(rows[i].ID) || item.Status != string(rows[i].Status) || item.ErrorMessage != rows[i].ErrorMessage || item.AttemptCount != 1 {
				t.Errorf("%s changed item %d", name, i)
			}
		}
	}
	router := chi.NewRouter()
	(&controllers.BatchIntakeController{Svc: reader}).Register(router)
	res := httptest.NewRecorder()
	router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/batches/retry", nil))
	check("status", res, http.StatusOK)
	check("replay", postBatch(t, reader, body), http.StatusAccepted)
}

func assertSafeSpawnDiagnostic(t *testing.T, svc *batchintake.Service, item domain.BatchIntakeItem) {
	t.Helper()
	if item.ErrorMessage == "" || strings.Contains(item.ErrorMessage, item.Prompt) || strings.Contains(item.ErrorMessage, "synthetic-private-detail") {
		t.Error("stored spawn diagnostic missing or contains private launcher text")
	}
	router := chi.NewRouter()
	(&controllers.BatchIntakeController{Svc: svc}).Register(router)
	res := httptest.NewRecorder()
	router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/batches/"+item.BatchID, nil))
	body := res.Body.String()
	if res.Code != http.StatusOK || !strings.Contains(body, item.ErrorMessage) || strings.Contains(body, item.Prompt) || strings.Contains(body, "synthetic-private-detail") {
		t.Error("batch status missing diagnostic or exposes private launcher text")
	}
}

// The slot advances on a persisted done report, nothing else. Two independent
// tasks run one at a time: a terminated session without a report never
// completes its item, and the persisted done report wakes the drain so the
// next task starts automatically exactly once; a restart plus a replay of the
// same plan duplicates nothing.
func TestBatchIntakeReportDrivenSlotAndRestart(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	reports := newTestReportService(t, store, svc)
	ctx := context.Background()
	plan2 := plan("batch-x", 2)

	if _, err := svc.Enqueue(ctx, "batch-x", plan2); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForRollup(t, svc, "batch-x", domain.BatchIntakeRollup{Claimed: 1, Pending: 1})
	waitForLinkedClaim(t, svc, "batch-x")
	if got := len(spawner.spawns()); got != 1 {
		t.Fatalf("spawned %d tasks while the slot must hold one", got)
	}

	firstSession := *mustSessionID(t, svc, "batch-x", "batch-x-item-1")
	rec, ok, err := store.GetSession(ctx, firstSession)
	if err != nil || !ok {
		t.Fatalf("linked session %s: ok=%v err=%v", firstSession, ok, err)
	}
	rec.IsTerminated = true
	if err := store.UpdateSession(ctx, rec); err != nil {
		t.Fatalf("terminate session without a report: %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if items, err := svc.Status(ctx, "batch-x"); err != nil {
		t.Fatalf("Status: %v", err)
	} else if rollupOf(items).Done != 0 {
		t.Fatalf("terminated session without a report reported done: %+v", rollupOf(items))
	}
	if got := len(spawner.spawns()); got != 1 {
		t.Fatalf("terminated-without-report changed the slot: %d spawns", got)
	}

	reportDone(t, reports, firstSession)
	waitForRollup(t, svc, "batch-x", domain.BatchIntakeRollup{Done: 1, Claimed: 1})
	waitForLinkedClaim(t, svc, "batch-x")
	spawned := spawner.spawns()
	if len(spawned) != 2 || spawned[1].ClientRequestID != "batch-x:item-2" {
		t.Fatalf("done report did not start the next task exactly once: %#v", spawned)
	}

	secondSession := *mustSessionID(t, svc, "batch-x", "batch-x-item-2")
	reportDone(t, reports, secondSession)
	waitForRollup(t, svc, "batch-x", domain.BatchIntakeRollup{Done: 2})
	if got := len(spawner.spawns()); got != 2 {
		t.Fatalf("total spawns = %d, want exactly 2", got)
	}

	restarted := batchintake.New(ctx, batchintake.Deps{Store: store, Spawner: spawner})
	restarted.Recover(ctx)
	replay, err := restarted.Enqueue(ctx, "batch-x", plan2)
	if err != nil {
		t.Fatalf("replay Enqueue: %v", err)
	}
	if replay[0].ID != "batch-x-item-1" || replay[1].ID != "batch-x-item-2" {
		t.Fatalf("replay resolved to different rows: %#v", replay)
	}
	time.Sleep(150 * time.Millisecond)
	if got := len(spawner.spawns()); got != 2 {
		t.Fatalf("restart+replay duplicated dispatches: %d spawns", got)
	}
	waitForRollup(t, restarted, "batch-x", domain.BatchIntakeRollup{Done: 2})
}

// CriterionPRMerged must never confirm from an arbitrary done: no durable PR
// merge fact is addressable by a plan task id in this slice, so the dependent
// item stays explicitly held even after its reference task reports done.
func TestBatchIntakeDependencyHoldsWithoutPRFact(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	reports := newTestReportService(t, store, svc)
	ctx := context.Background()
	items := plan("batch-h", 3)
	items[1].Plan = &domain.BatchIntakePlanFacts{Needs: []domain.TaskDependency{
		{TaskID: "batch-h-item-1", Requires: domain.CriterionPRMerged},
	}}

	if _, err := svc.Enqueue(ctx, "batch-h", items); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	waitForRollup(t, svc, "batch-h", domain.BatchIntakeRollup{Claimed: 1, Pending: 2})
	waitForLinkedClaim(t, svc, "batch-h")

	reportDone(t, reports, *mustSessionID(t, svc, "batch-h", "batch-h-item-1"))
	waitForRollup(t, svc, "batch-h", domain.BatchIntakeRollup{Done: 1, Claimed: 1, Pending: 1})
	waitForLinkedClaim(t, svc, "batch-h")
	mustSessionID(t, svc, "batch-h", "batch-h-item-3")
	if got := len(spawner.spawns()); got != 2 {
		t.Fatalf("held dependency started without a PR merge fact: %d spawns", got)
	}
	waitForRollup(t, svc, "batch-h", domain.BatchIntakeRollup{Done: 1, Claimed: 1, Pending: 1})
}

// flakyLinkStore injects one durable-link failure while keeping the real
// temporary SQLite store underneath.
type flakyLinkStore struct {
	*sqlite.Store
	failStart atomic.Int32
}

func (f *flakyLinkStore) MarkBatchIntakeItemStarted(ctx context.Context, id domain.BatchIntakeItemID, attempt int64, sessionID domain.SessionID, now time.Time) (bool, error) {
	if f.failStart.CompareAndSwap(1, 0) {
		return false, errors.New("injected durable link failure")
	}
	return f.Store.MarkBatchIntakeItemStarted(ctx, id, attempt, sessionID, now)
}

// A durable-link failure after a successful spawn must fail closed: the item
// is released with the recorded reason, the pass stops, no next task starts,
// and a later kick re-dispatches this item first — exactly once more, under
// the same client request id.
func TestBatchIntakeLinkFailureFailsClosed(t *testing.T) {
	base := sqlitetest.MustOpen(t)
	seed := func(id string) {
		t.Helper()
		if err := base.UpsertProject(context.Background(), domain.ProjectRecord{
			ID: id, Path: "/tmp/" + id, RegisteredAt: time.Now().UTC().Truncate(time.Second),
		}); err != nil {
			t.Fatalf("seed project %s: %v", id, err)
		}
	}
	seed("batched")
	spawner := &fakeSpawner{store: base}
	wrapped := &flakyLinkStore{Store: base}
	wrapped.failStart.Store(1)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	svc := batchintake.New(ctx, batchintake.Deps{Store: wrapped, Spawner: spawner})
	reports := newTestReportService(t, base, svc)

	if _, err := svc.Enqueue(ctx, "batch-1", plan("batch-1", 2)); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var items []domain.BatchIntakeItem
	var err error
	for {
		items, err = svc.Status(ctx, "batch-1")
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		unsettled := items[0].ID == "batch-1-item-1" && items[0].Status == domain.BatchIntakePending && items[0].AttemptCount == 1 && items[0].ErrorMessage != ""
		if unsettled && len(spawner.spawns()) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("link failure was not fail-closed; items=%#v", items)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if items[1].Status != domain.BatchIntakePending {
		t.Fatalf("next task started past an unsettled link: %#v", items[1])
	}

	svc.Kick()
	waitForLinkedClaim(t, svc, "batch-1")
	spawned := spawner.spawns()
	if len(spawned) != 2 || spawned[1].ClientRequestID != "batch-1:item-1" {
		t.Fatalf("re-dispatch must replay the unsettled item first: %#v", spawned)
	}
	reportDone(t, reports, *mustSessionID(t, svc, "batch-1", "batch-1-item-1"))
	waitForRollup(t, svc, "batch-1", domain.BatchIntakeRollup{Done: 1, Claimed: 1})
	waitForLinkedClaim(t, svc, "batch-1")
	reportDone(t, reports, *mustSessionID(t, svc, "batch-1", "batch-1-item-2"))
	drainToCompletion(t, svc, reports, "batch-1", domain.BatchIntakeRollup{Done: 2})
	spawned = spawner.spawns()
	if len(spawned) != 3 || spawned[2].ClientRequestID != "batch-1:item-2" {
		t.Fatalf("post-recovery order broken: %#v", spawned)
	}
}

// postBatch is the synthetic HTTP entry used by the intake acceptance tests:
// the real service over the real temporary store, with the drain goroutine
// already stopped so no dispatch state can interfere with the ack.
func postBatch(t *testing.T, svc *batchintake.Service, body string) *httptest.ResponseRecorder {
	t.Helper()
	router := chi.NewRouter()
	(&controllers.BatchIntakeController{Svc: svc}).Register(router)
	res := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/batches", strings.NewReader(body))
	router.ServeHTTP(res, req)
	return res
}

// A mixed re-submission — one client request id from an existing batch plus a
// brand new item under a different batch id — must be rejected atomically
// before any new row persists, and the ack must never advertise work its rows
// do not belong to. Whole-batch replay and coherent same-batch appends stay
// exact.
func TestBatchIntakeRejectsMixedCrossBatchReplayAtomically(t *testing.T) {
	base := sqlitetest.MustOpen(t)
	seed := func(id string) {
		t.Helper()
		if err := base.UpsertProject(context.Background(), domain.ProjectRecord{
			ID: id, Path: "/tmp/" + id, RegisteredAt: time.Now().UTC().Truncate(time.Second),
		}); err != nil {
			t.Fatalf("seed project %s: %v", id, err)
		}
	}
	seed("batched")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	svc := batchintake.New(ctx, batchintake.Deps{
		Store: base, Spawner: &fakeSpawner{store: base},
		NewID: func() string { return "c-generated" },
	})
	router := chi.NewRouter()
	(&controllers.BatchIntakeController{Svc: svc}).Register(router)
	get := func(batchID string) *httptest.ResponseRecorder {
		res := httptest.NewRecorder()
		router.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/batches/"+batchID, nil))
		return res
	}

	res := postBatch(t, svc, `{"batchId":"batch-a","projectId":"batched","items":[{"id":"a","spawnClientRequestId":"req-a","prompt":"Task a"}]}`)
	if res.Code != http.StatusAccepted || !strings.Contains(res.Body.String(), `"batchId":"batch-a"`) || !strings.Contains(res.Body.String(), `"pending":1`) {
		t.Fatalf("first accept = %d body=%s", res.Code, res.Body.String())
	}

	res = postBatch(t, svc, `{"batchId":"batch-a","projectId":"batched","items":[{"id":"a","spawnClientRequestId":"req-a","prompt":"Task a"}]}`)
	if res.Code != http.StatusAccepted || !strings.Contains(res.Body.String(), `"pending":1`) {
		t.Fatalf("whole-batch replay = %d body=%s", res.Code, res.Body.String())
	}
	if get("batch-a").Code != http.StatusOK || !strings.Contains(get("batch-a").Body.String(), `"pending":1`) {
		t.Fatalf("status read after replay is wrong: %s", get("batch-a").Body.String())
	}

	res = postBatch(t, svc, `{"batchId":"batch-b","projectId":"batched","items":[{"id":"a","spawnClientRequestId":"req-a","prompt":"Task a"},{"id":"b","spawnClientRequestId":"req-b","prompt":"Task b"}]}`)
	if res.Code != http.StatusConflict {
		t.Fatalf("mixed cross-batch replay must be rejected atomically, got %d body=%s", res.Code, res.Body.String())
	}
	if rows := get("batch-a"); !strings.Contains(rows.Body.String(), `"pending":1`) || strings.Contains(rows.Body.String(), `"batchId":"batch-b"`) {
		t.Fatalf("partial write after rejection: %s", rows.Body.String())
	}
	if get("batch-b").Code != http.StatusNotFound {
		t.Fatalf("batch-b must not exist after rejection: %d", get("batch-b").Code)
	}
	if _, ok, _ := base.GetBatchIntakeItemByClientRequest(ctx, "req-b"); ok {
		t.Fatalf("new item req-b persisted despite the rejection")
	}

	res = postBatch(t, svc, `{"projectId":"batched","items":[{"id":"c","spawnClientRequestId":"req-c","prompt":"Task c"}]}`)
	if res.Code != http.StatusAccepted || !strings.Contains(res.Body.String(), `"batchId":"batch-c-generated"`) {
		t.Fatalf("generated id accept = %d body=%s", res.Code, res.Body.String())
	}

	res = postBatch(t, svc, `{"projectId":"ghost","items":[{"id":"g","spawnClientRequestId":"req-g","prompt":"Task g"}]}`)
	if res.Code != http.StatusNotFound || !strings.Contains(res.Body.String(), "PROJECT_NOT_FOUND") {
		t.Fatalf("unknown project = %d body=%s, want 404 PROJECT_NOT_FOUND", res.Code, res.Body.String())
	}
	res = postBatch(t, svc, `{"batchId":"batch-a","projectId":"batched","items":[{"id":"a","spawnClientRequestId":"req-new-id","prompt":"Task a"}]}`)
	if res.Code != http.StatusConflict || !strings.Contains(res.Body.String(), "batch_item_id_exists") || !strings.Contains(res.Body.String(), "item id a already exists in batch batch-a") {
		t.Fatalf("colliding item id = %d body=%s, want 409 naming the offending item", res.Code, res.Body.String())
	}
	long := strings.Repeat("x", 16385)
	res = postBatch(t, svc, `{"batchId":"batch-l","projectId":"batched","items":[{"id":"l","spawnClientRequestId":"req-l","prompt":"`+long+`"}]}`)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "batch_item_invalid") {
		t.Fatalf("oversized prompt = %d body=%s, want 400", res.Code, res.Body.String())
	}
}

func waitForHoldReason(t *testing.T, svc *batchintake.Service, batchID, itemID string) domain.BatchIntakeItem {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		items, err := svc.Status(context.Background(), batchID)
		if err != nil {
			t.Fatalf("Status: %v", err)
		}
		for _, item := range items {
			if item.ID == domain.BatchIntakeItemID(itemID) && item.Status == domain.BatchIntakePending && item.ErrorMessage != "" {
				return item
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("item %s was never held with a reason; items=%#v", itemID, items)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Routing holds (#713): an item whose plan names authorized hosts that
// exclude this host stays pending with its reason — never dispatched here,
// never failed, no fallback — and dispatches once the plan admits this host.
func TestBatchIntakeHoldsItemForAuthorizedHost(t *testing.T) {
	_, svc, spawner, cancel := newTestService(t)
	defer cancel()
	ctx := context.Background()
	items := plan("batch-1", 1)
	items[0].Plan = &domain.BatchIntakePlanFacts{Repository: "acme/repo", Revision: "r1", AllowedHosts: []string{"h_remote"}}
	if _, err := svc.Enqueue(ctx, "batch-1", items); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	held := waitForHoldReason(t, svc, "batch-1", "batch-1-item-1")
	if !strings.Contains(held.ErrorMessage, "waiting for an authorized host") {
		t.Fatalf("hold reason = %q, want the authorized-host explanation", held.ErrorMessage)
	}
	if len(spawner.spawns()) != 0 {
		t.Fatalf("unroutable item dispatched %d spawn(s)", len(spawner.spawns()))
	}

	// The second profile admits this host: the same plan dispatches there.
	store2, _, spawner2, cancel2 := newTestService(t)
	defer cancel2()
	authorized := plan("batch-1", 1)
	authorized[0].Plan = &domain.BatchIntakePlanFacts{Repository: "acme/repo", Revision: "r1", AllowedHosts: []string{"h_local", "h_remote"}}
	routed := batchintake.New(ctx, batchintake.Deps{Store: store2, Spawner: spawner2, HostID: "h_local"})
	if _, err := routed.Enqueue(ctx, "batch-1", authorized); err != nil {
		t.Fatalf("Enqueue on the authorized host: %v", err)
	}
	completion := newTestReportService(t, store2, routed)
	drainToCompletion(t, routed, completion, "batch-1", domain.BatchIntakeRollup{Done: 1})
	if len(spawner2.spawns()) != 1 {
		t.Fatalf("authorized item did not dispatch: %d spawns", len(spawner2.spawns()))
	}
}

// A QA-only host does not serve the batch queue at all: every item stays
// pending with the reason, nothing is spawned or failed. Explicitly assigned
// QA work goes through the direct spawn boundary instead.
func TestBatchIntakeQAOnlyHostHoldsEveryItem(t *testing.T) {
	store, _, spawner, cancel := newTestService(t)
	defer cancel()
	ctx := context.Background()
	svc := batchintake.New(ctx, batchintake.Deps{Store: store, Spawner: spawner, HostID: "h_qa", HostRole: domain.HostRoleQAOnly})
	items := plan("batch-1", 2)
	items[0].Plan = &domain.BatchIntakePlanFacts{Repository: "acme/repo", Revision: "r1", AllowedHosts: []string{"h_qa"}}
	if _, err := svc.Enqueue(ctx, "batch-1", items); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	held := waitForHoldReason(t, svc, "batch-1", "batch-1-item-1")
	if !strings.Contains(held.ErrorMessage, "QA-only") {
		t.Fatalf("hold reason = %q, want the QA-only explanation", held.ErrorMessage)
	}
	list, err := svc.Status(ctx, "batch-1")
	if err != nil || list[1].Status != domain.BatchIntakePending || list[1].ErrorMessage != "" {
		t.Fatalf("later item disturbed by the hold: %#v err=%v", list[1], err)
	}
	if len(spawner.spawns()) != 0 {
		t.Fatalf("QA-only host dispatched %d spawn(s)", len(spawner.spawns()))
	}
}

// Two distinct intake requests for one issue must reach the same existing
// issue admission boundary. The explicit ownership refusal is not a done
// outcome, not a transient retry, and must not block an independent item.
func TestBatchIntakeIssueAdmissionUsesStoredIssue(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	items := plan("issue-admission", 3)
	items[0].Plan = &domain.BatchIntakePlanFacts{SpawnIssue: "fixture/repo#42", Harness: string(domain.HarnessClaudeCode)}
	items[1].Plan = &domain.BatchIntakePlanFacts{SpawnIssue: "fixture/repo#42"}
	items[2].Plan = &domain.BatchIntakePlanFacts{SpawnIssue: "fixture/repo#43"}
	spawner.refuse = map[string]error{
		items[1].SpawnClientRequestID: apierr.Conflict("SPAWN_ISSUE_ALREADY_OWNED", "private owner text", nil),
	}
	if _, err := svc.Enqueue(t.Context(), "issue-admission", items); err != nil {
		t.Fatal(err)
	}
	waitForLinkedClaim(t, svc, "issue-admission")
	reports := newTestReportService(t, store, svc)
	reportDone(t, reports, *mustSessionID(t, svc, "issue-admission", string(items[0].ID)))
	waitForRollup(t, svc, "issue-admission", domain.BatchIntakeRollup{Claimed: 1, Done: 1, Failed: 1})
	waitForLinkedClaim(t, svc, "issue-admission")
	got := spawner.spawns()
	if len(got) != 3 || got[0].IssueID != "fixture/repo#42" || got[1].IssueID != got[0].IssueID ||
		got[2].IssueID != "fixture/repo#43" || got[0].ClientRequestID == got[1].ClientRequestID ||
		got[0].Harness != domain.HarnessClaudeCode {
		t.Fatalf("stored issue did not reach admission: %#v", got)
	}
	duplicate, ok, err := store.GetBatchIntakeItem(t.Context(), items[1].ID)
	if err != nil || !ok || duplicate.Status != domain.BatchIntakeFailed || duplicate.SessionID != nil ||
		duplicate.AttemptCount != 1 || duplicate.ErrorMessage != "spawn rejected: issue already owned" {
		t.Fatalf("duplicate must fail without a session or leaked error: %+v, %v", duplicate, err)
	}
	reportDone(t, reports, *mustSessionID(t, svc, "issue-admission", string(items[2].ID)))
	waitForRollup(t, svc, "issue-admission", domain.BatchIntakeRollup{Done: 2, Failed: 1})
	svc.Kick()
	if got := spawner.spawns(); len(got) != 3 {
		t.Fatalf("failed duplicate repeated: %d", len(got))
	}
}

// Live-B independence remains HOLD: wait visibility is not evidence that
// the worker released actual capacity or its worktree/account. #555 supplies
// real capacity and launch binding in a separate acceptance slice.
func TestBatchIntakeWaitingWorkerKeepsClaimAndActualSlot(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	reports := newTestReportService(t, store, svc)
	ctx := t.Context()
	items := plan("wait", 20)
	for i := range items {
		items[i].ID = domain.BatchIntakeItemID(string(rune('A' + i)))
		items[i].Plan = &domain.BatchIntakePlanFacts{Repository: "acme/repo", Worktree: "worktree-" + string(items[i].ID)}
	}
	if _, err := svc.Enqueue(ctx, "wait", items); err != nil {
		t.Fatal(err)
	}
	waitForLinkedClaim(t, svc, "wait")
	reportDone(t, reports, *mustSessionID(t, svc, "wait", "A"))
	waitForRollup(t, svc, "wait", domain.BatchIntakeRollup{Done: 1, Claimed: 1, Pending: 18})
	waitForLinkedClaim(t, svc, "wait")
	b := *mustSessionID(t, svc, "wait", "B")
	rec, ok, err := store.GetSession(ctx, b)
	if !ok || err != nil {
		t.Fatal(err)
	}
	rec.Activity.State = domain.ActivityBlocked
	if err := store.UpdateSession(ctx, rec); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		svc.Kick()
	}
	// The same fake adapter returns /ws for every session. Distinct plan
	// labels cannot justify another actual launch into that resource.
	time.Sleep(100 * time.Millisecond)
	row, ok, err := store.GetBatchIntakeItem(ctx, "B")
	if !ok || err != nil || row.SessionID == nil || *row.SessionID != b || row.AttemptCount != 1 || row.Status != domain.BatchIntakeClaimed {
		t.Fatalf("lost B: %+v %v", row, err)
	}
	if len(spawner.spawns()) != 2 {
		t.Fatalf("unproven live concurrency: %d", len(spawner.spawns()))
	}
	for _, item := range items[2:] {
		row, found, err := store.GetBatchIntakeItem(ctx, item.ID)
		if err != nil || !found || row.Status != domain.BatchIntakePending || row.AttemptCount != 0 || row.SessionID != nil {
			t.Fatalf("claimed and released work despite no proven slot: %+v %v", row, err)
		}
	}
}

// Two unlaunched blockers cannot own a live worker slot. Their exact
// pre-dispatch receipts survive restart; 18 other tasks complete serially,
// under the existing single-slot and durable done-report rules.
func TestBatchIntakePendingOnlyHoldsAllowEighteen(t *testing.T) {
	store, svc, spawner, cancel := newTestService(t)
	ctx := t.Context()
	items := plan("pending", 20)
	for i := range items {
		items[i].ID = domain.BatchIntakeItemID(string(rune('A' + i)))
		items[i].Plan = &domain.BatchIntakePlanFacts{Repository: "acme/repo", Worktree: "nominal-" + string(items[i].ID)}
	}
	items[0].Plan.AllowedHosts = []string{"h_other"}
	items[1].Plan.Needs = []domain.TaskDependency{{TaskID: "A", Requires: domain.CriterionPRMerged}}
	if _, err := svc.Enqueue(ctx, "pending", items); err != nil {
		t.Fatal(err)
	}
	waitForLinkedClaim(t, svc, "pending")
	mustSessionID(t, svc, "pending", "C")
	if waitForHoldReason(t, svc, "pending", "A").ErrorMessage != "waiting for an authorized host (not dispatched)" ||
		waitForHoldReason(t, svc, "pending", "B").ErrorMessage != "waiting on unconfirmed dependency (not dispatched)" {
		t.Fatal("missing durable pre-dispatch receipts")
	}
	cancel()
	restartCtx, restartCancel := context.WithCancel(ctx)
	defer restartCancel()
	restarted := batchintake.New(restartCtx, batchintake.Deps{Store: store, Spawner: spawner})
	restarted.Recover(ctx)
	reports := newTestReportService(t, store, restarted)
	for i := 2; i < len(items); i++ {
		deadline := time.Now().Add(3 * time.Second)
		for {
			row, ok, err := store.GetBatchIntakeItem(ctx, items[i].ID)
			if err != nil || !ok {
				t.Fatal(err)
			}
			if row.SessionID != nil {
				reportDone(t, reports, *row.SessionID)
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("pending-only eligible item %s never started", row.ID)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitForRollup(t, restarted, "pending", domain.BatchIntakeRollup{Done: 18, Pending: 2})
	if len(spawner.spawns()) != 18 || spawner.maxInFlt.Load() != 1 {
		t.Fatalf("wrong serial admission count %d peak %d", len(spawner.spawns()), spawner.maxInFlt.Load())
	}
	for _, id := range []domain.BatchIntakeItemID{"A", "B"} {
		row, ok, err := store.GetBatchIntakeItem(ctx, id)
		if err != nil || !ok || row.SessionID != nil || row.Status != domain.BatchIntakePending {
			t.Fatalf("unlaunched hold lost: %+v %v", row, err)
		}
	}
}

func TestBatchIntakeCannotForgePredispatchReceiptOrReplayUnknown(t *testing.T) {
	store, svc, spawner, _ := newTestService(t)
	ctx := t.Context()
	items := plan("forged", 2)
	foreign := domain.SessionID("unrelated")
	items[0].SessionID = &foreign
	items[0].AttemptCount = 91
	items[0].ErrorMessage = "waiting for an authorized host (not dispatched)"
	items[0].Plan = &domain.BatchIntakePlanFacts{UnknownOutcome: true, AllowedHosts: []string{"h_other"}}
	stored, err := svc.Enqueue(ctx, "forged", items)
	if err != nil || len(stored) != 2 {
		t.Fatal(err)
	}
	if stored[0].AttemptCount != 0 || stored[0].SessionID != nil || stored[0].ErrorMessage != "" {
		t.Fatal("caller forged lifecycle receipt")
	}
	row := waitForHoldReason(t, svc, "forged", string(items[0].ID))
	if strings.Contains(row.ErrorMessage, "(not dispatched)") {
		t.Fatal("unknown outcome received a safe-skip receipt")
	}
	items[0].Plan.UnknownOutcome = false
	replayed, err := svc.Enqueue(ctx, "forged", items)
	if err != nil || len(replayed) != 2 || replayed[0].Plan == nil || !replayed[0].Plan.UnknownOutcome {
		t.Fatal("replay overwrote approved unknown-outcome fact")
	}
	for range 3 {
		svc.Kick()
	}
	time.Sleep(100 * time.Millisecond)
	next, found, err := store.GetBatchIntakeItem(ctx, items[1].ID)
	if err != nil || !found || next.AttemptCount != 0 || next.SessionID != nil || len(spawner.spawns()) != 0 {
		t.Fatal("unknown outcome bypassed")
	}
}

type refusingCompletionStore struct {
	*sqlite.Store
	allow       atomic.Bool
	refused     chan struct{}
	readBlocked atomic.Bool
	readRefused chan struct{}
	loseACK     atomic.Bool
	lostACK     chan struct{}
}

func (f *refusingCompletionStore) CompleteLinkedBatchIntakeItem(ctx context.Context, id domain.BatchIntakeItemID, attempt int64, sessionID domain.SessionID, now time.Time) (bool, error) {
	if !f.allow.Load() {
		select {
		case f.refused <- struct{}{}:
		default:
		}
		return false, nil
	}
	applied, err := f.Store.CompleteLinkedBatchIntakeItem(ctx, id, attempt, sessionID, now)
	if err == nil && applied && f.loseACK.CompareAndSwap(true, false) {
		f.lostACK <- struct{}{}
		return false, errors.New("synthetic lost settlement acknowledgement")
	}
	return applied, err
}

func (f *refusingCompletionStore) ListReportsBySession(ctx context.Context, id domain.SessionID) ([]domain.ReportRecord, error) {
	reports, err := f.Store.ListReportsBySession(ctx, id)
	if err == nil && f.readBlocked.Load() {
		for _, report := range reports {
			if report.State == domain.ReportDone {
				select {
				case f.readRefused <- struct{}{}:
				default:
				}
				return nil, errors.New("synthetic report read failure")
			}
		}
	}
	return reports, err
}

func TestBatchIntakeUnappliedCompletionHoldsUntilConfirmed(t *testing.T) {
	base := sqlitetest.MustOpen(t)
	ctx := t.Context()
	if err := base.UpsertProject(ctx, domain.ProjectRecord{ID: "batched", Path: "/tmp/batched", RegisteredAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	spawner := &fakeSpawner{store: base}
	wrapped := &refusingCompletionStore{Store: base, refused: make(chan struct{}, 1)}
	svc := batchintake.New(ctx, batchintake.Deps{Store: wrapped, Spawner: spawner})
	reports := newTestReportService(t, base, svc)
	if _, err := svc.Enqueue(ctx, "unapplied", plan("unapplied", 2)); err != nil {
		t.Fatal(err)
	}
	waitForLinkedClaim(t, svc, "unapplied")
	reportDone(t, reports, *mustSessionID(t, svc, "unapplied", "unapplied-item-1"))
	for range 2 {
		select {
		case <-wrapped.refused:
		case <-time.After(3 * time.Second):
			t.Fatal("completion not attempted")
		}
		row, ok, err := base.GetBatchIntakeItem(ctx, "unapplied-item-2")
		if err != nil || !ok || row.AttemptCount != 0 || row.SessionID != nil || len(spawner.spawns()) != 1 {
			t.Fatalf("unapplied settlement advanced: %+v %v", row, err)
		}
	}
	wrapped.allow.Store(true)
	// The daemon must recheck the same linked completion without another
	// event or a manual Kick. No new work was admitted during the refusal.
	waitForRollup(t, svc, "unapplied", domain.BatchIntakeRollup{Done: 1, Claimed: 1})
	waitForLinkedClaim(t, svc, "unapplied")
	reportDone(t, reports, *mustSessionID(t, svc, "unapplied", "unapplied-item-2"))
	waitForRollup(t, svc, "unapplied", domain.BatchIntakeRollup{Done: 2})
}

func TestBatchIntakeLinkedSettlementReadAndLostACKRecoverWithoutKick(t *testing.T) {
	for _, fault := range []string{"report read", "lost settlement ACK"} {
		t.Run(fault, func(t *testing.T) {
			base := sqlitetest.MustOpen(t)
			ctx := t.Context()
			if err := base.UpsertProject(ctx, domain.ProjectRecord{ID: "batched", Path: "/tmp/batched", RegisteredAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			spawner := &fakeSpawner{store: base}
			wrapped := &refusingCompletionStore{Store: base, readRefused: make(chan struct{}, 1), lostACK: make(chan struct{}, 1)}
			wrapped.allow.Store(true)
			wrapped.readBlocked.Store(fault == "report read")
			wrapped.loseACK.Store(fault == "lost settlement ACK")
			svc := batchintake.New(ctx, batchintake.Deps{Store: wrapped, Spawner: spawner})
			reports := newTestReportService(t, base, svc)
			if _, err := svc.Enqueue(ctx, "retry", plan("retry", 2)); err != nil {
				t.Fatal(err)
			}
			waitForLinkedClaim(t, svc, "retry")
			sessionID := *mustSessionID(t, svc, "retry", "retry-item-1")
			reportDone(t, reports, sessionID)
			if fault == "report read" {
				select {
				case <-wrapped.readRefused:
				case <-time.After(3 * time.Second):
					t.Fatal("report read refusal was not observed")
				}
			} else {
				select {
				case <-wrapped.lostACK:
				case <-time.After(3 * time.Second):
					t.Fatal("lost completion acknowledgement was not observed")
				}
			}
			row, ok, err := base.GetBatchIntakeItem(ctx, "retry-item-2")
			if err != nil || !ok || row.AttemptCount != 0 || row.SessionID != nil || len(spawner.spawns()) != 1 {
				t.Fatalf("unconfirmed settlement advanced: %+v %v", row, err)
			}
			wrapped.readBlocked.Store(false)
			waitForRollup(t, svc, "retry", domain.BatchIntakeRollup{Done: 1, Claimed: 1})
			waitForLinkedClaim(t, svc, "retry")
			reportDone(t, reports, *mustSessionID(t, svc, "retry", "retry-item-2"))
			waitForRollup(t, svc, "retry", domain.BatchIntakeRollup{Done: 2})
			if got := len(spawner.spawns()); got != 2 {
				t.Fatalf("settlement retried the launch: %d spawns", got)
			}
		})
	}
}
