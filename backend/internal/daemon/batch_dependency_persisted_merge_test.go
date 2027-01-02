package daemon

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	batchintake "github.com/aoagents/agent-orchestrator/backend/internal/service/batchintake"
	reportsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/report"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// dependencyProofStore keeps every real SQLite operation. The idle signal lets
// the test wait for a completed pending-only drain without a negative sleep.
type dependencyProofStore struct {
	*sqlite.Store
	idle chan struct{}
}

func (s *dependencyProofStore) ClaimNextBatchIntakeItemIfIdle(ctx context.Context, now, lease time.Time, skipped ...domain.BatchIntakeItemID) (domain.BatchIntakeItem, bool, error) {
	item, ok, err := s.Store.ClaimNextBatchIntakeItemIfIdle(ctx, now, lease, skipped...)
	if err == nil && !ok {
		select {
		case s.idle <- struct{}{}:
		default:
		}
	}
	return item, ok, err
}

type dependencyProofCalls struct {
	mu        sync.Mutex
	byRequest map[string]int
}

func (c *dependencyProofCalls) count(request string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.byRequest[request]
}

// No provider, workspace or runtime is launched. The fake boundary still
// creates and commits the same durable client-request session receipt.
type dependencyProofSpawner struct {
	store *sqlite.Store
	calls *dependencyProofCalls
}

func (f *dependencyProofSpawner) Spawn(ctx context.Context, cfg ports.SpawnConfig) (domain.Session, int, int, error) {
	f.calls.mu.Lock()
	f.calls.byRequest[cfg.ClientRequestID]++
	f.calls.mu.Unlock()
	if cfg.ClientRequestID != "dependency-request-B" {
		return domain.Session{}, 0, 0, errors.New("unexpected dispatch request")
	}
	now := time.Now().UTC()
	session, fresh, err := f.store.CreateClientRequestSession(ctx, domain.SessionRecord{
		ProjectID: cfg.ProjectID, Kind: cfg.Kind, Harness: domain.HarnessClaudeCode,
		ClientRequestID: cfg.ClientRequestID, ClientRequestHash: cfg.ClientRequestHash,
		Activity:  domain.Activity{State: domain.ActivityActive, LastActivityAt: now},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		return domain.Session{}, 0, 0, err
	}
	if !fresh {
		return domain.Session{}, 0, 0, errors.New("duplicate dispatch request")
	}
	if err := f.store.CommitClientRequestSession(ctx, session.ID); err != nil {
		return domain.Session{}, 0, 0, err
	}
	return domain.Session{ID: session.ID}, 1, 0, nil
}

func TestBatchDependencyPersistedMergeWakeAcrossRestart(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if store != nil {
			_ = store.Close()
		}
	}()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const batch = "dependency-proof"
	const project = "dependency-project"
	const prURL = "https://github.com/acme/fixture/pull/42"
	start := time.Now().UTC().Add(-time.Minute)
	must(store.UpsertProject(ctx, domain.ProjectRecord{ID: project, Path: "/synthetic/dependency-project", RegisteredAt: start}))
	plan := []domain.BatchIntakeItem{
		{ID: "dependency-A", BatchID: batch, ProjectID: project, SpawnClientRequestID: "dependency-request-A", Prompt: "Synthetic A", Status: domain.BatchIntakePending, CreatedAt: start, UpdatedAt: start, Plan: &domain.BatchIntakePlanFacts{Repository: "acme/fixture"}},
		{ID: "dependency-B", BatchID: batch, ProjectID: project, SpawnClientRequestID: "dependency-request-B", Prompt: "Synthetic B", Status: domain.BatchIntakePending, CreatedAt: start, UpdatedAt: start, Plan: &domain.BatchIntakePlanFacts{Repository: "acme/fixture", Needs: []domain.TaskDependency{{TaskID: "dependency-A", Requires: domain.CriterionPRMerged}}}},
	}
	// Start at a real persisted predecessor receipt. A has finished its
	// implementation task but its PR is deliberately not merged yet.
	if _, err := store.EnqueueBatchIntake(ctx, plan); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := store.ClaimNextBatchIntakeItemIfIdle(ctx, start.Add(time.Second), start.Add(30*time.Second))
	if err != nil || !ok || claimed.ID != plan[0].ID {
		t.Fatalf("predecessor claim: %+v %v %v", claimed, ok, err)
	}
	workerTime := start.Add(2 * time.Second)
	worker, fresh, err := store.CreateClientRequestSession(ctx, domain.SessionRecord{
		ProjectID: project, Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		ClientRequestID: claimed.SpawnClientRequestID, ClientRequestHash: "v1:" + claimed.SpawnClientRequestID,
		Activity:  domain.Activity{State: domain.ActivityIdle, LastActivityAt: workerTime},
		CreatedAt: workerTime, UpdatedAt: workerTime,
	})
	if err != nil || !fresh {
		t.Fatalf("predecessor session: %v %v", fresh, err)
	}
	must(store.CommitClientRequestSession(ctx, worker.ID))
	if linked, err := store.MarkBatchIntakeItemStarted(ctx, claimed.ID, claimed.AttemptCount, worker.ID, workerTime); err != nil || !linked {
		t.Fatalf("predecessor link: %v %v", linked, err)
	}
	prCreated := start.Add(3 * time.Second)
	pr := domain.PullRequest{
		URL: prURL, Number: 42, SessionID: worker.ID, Repo: "acme/fixture", Provider: "github", Host: "github.com", ProviderID: "PR_dependency_fixture",
		HeadSHA: strings.Repeat("a", 40), BaseSHA: strings.Repeat("b", 40), ProviderState: "OPEN", CI: domain.CIPassing,
		CreatedAtProvider: prCreated, UpdatedAt: prCreated, ObservedAt: prCreated,
	}
	write := func() {
		t.Helper()
		must(store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve))
	}
	write()
	report, err := reportsvc.New(reportsvc.Deps{Store: store}).Create(ctx, reportsvc.CreateInput{
		SessionID: worker.ID, State: domain.ReportDone, Note: "Implementation finished",
		Outputs: []domain.ReportOutput{{Kind: domain.ReportOutputPRCreated, Reference: prURL}},
	})
	must(err)
	if done, err := store.CompleteBatchIntakeItem(ctx, claimed.ID, claimed.AttemptCount, worker.ID, report.CreatedAt.Add(time.Nanosecond)); err != nil || !done {
		t.Fatalf("predecessor done: %v %v", done, err)
	}

	calls := &dependencyProofCalls{byRequest: make(map[string]int)}
	var cancel context.CancelFunc
	var unsubscribe func()
	var service *batchintake.Service
	var poller *cdc.Poller
	var epoch *dependencyProofStore
	stop := func() {
		if unsubscribe != nil {
			unsubscribe()
			unsubscribe = nil
		}
		if cancel != nil {
			cancel()
			cancel = nil
		}
	}
	defer stop()
	boot := func(replayFrom *int64) {
		t.Helper()
		var runCtx context.Context
		runCtx, cancel = context.WithCancel(ctx)
		epoch = &dependencyProofStore{Store: store, idle: make(chan struct{}, 1)}
		bus := cdc.NewBroadcaster()
		poller = cdc.NewPoller(store, bus, cdc.PollerConfig{})
		if replayFrom == nil {
			must(poller.SeekToHead(ctx))
		} else {
			poller = cdc.NewPoller(store, bus, cdc.PollerConfig{StartSeq: *replayFrom})
		}
		service = batchintake.New(runCtx, batchintake.Deps{Store: epoch, Spawner: &dependencyProofSpawner{store: store, calls: calls}})
		// Same production recovery + CDC subscription, real poller below.
		service.Recover(ctx)
		// Isolate the recovery pass from the subscription's initial Kick.
		// This prevents a leftover recovery wake from satisfying the later
		// merge assertion before the persisted PR event is polled.
		select {
		case <-epoch.idle:
		case <-time.After(5 * time.Second):
			t.Fatal("dependency recovery pass did not settle")
		}
		unsubscribe = bindBatchDependencyWake(bus, service.Kick)
	}
	quiet := func() {
		t.Helper()
		select {
		case <-epoch.idle:
		case <-time.After(5 * time.Second):
			t.Fatal("dependency drain did not settle")
		}
	}
	item := func(id domain.BatchIntakeItemID) domain.BatchIntakeItem {
		t.Helper()
		row, found, err := store.GetBatchIntakeItem(ctx, id)
		if err != nil || !found {
			t.Fatalf("read %s: %v %v", id, found, err)
		}
		return row
	}
	wait := func(accept func(domain.BatchIntakeItem) bool) domain.BatchIntakeItem {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			row := item(plan[1].ID)
			if accept(row) {
				return row
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("successor did not reach expected durable state: %+v", item(plan[1].ID))
		return domain.BatchIntakeItem{}
	}
	held := func(after int64) domain.BatchIntakeItem {
		t.Helper()
		quiet()
		row := wait(func(row domain.BatchIntakeItem) bool {
			return row.Status == domain.BatchIntakePending && row.AttemptCount > after && row.ErrorMessage != ""
		})
		if row.SessionID != nil || calls.count(plan[1].SpawnClientRequestID) != 0 {
			t.Fatalf("unmerged predecessor dispatched successor: %+v", row)
		}
		return row
	}
	restart := func(replayFrom *int64) {
		t.Helper()
		stop()
		must(store.Close())
		store = nil
		store, err = sqlite.Open(dir)
		must(err)
		boot(replayFrom)
	}

	boot(nil)
	openHeld := held(0)
	// Invalid graph submissions use the real service and must not persist.
	for _, bad := range []struct {
		batch string
		needs string
	}{
		{"missing-plan", "absent"},
		{"cycle-plan", "bad-cycle-plan"},
	} {
		id := "bad-" + bad.batch
		_, err := service.Enqueue(ctx, bad.batch, []domain.BatchIntakeItem{{
			ID: domain.BatchIntakeItemID(id), ProjectID: project, SpawnClientRequestID: id, Prompt: "Invalid fixture",
			Plan: &domain.BatchIntakePlanFacts{Needs: []domain.TaskDependency{{TaskID: bad.needs, Requires: domain.CriterionPRMerged}}},
		}})
		if err == nil {
			t.Fatal("invalid graph admitted", bad.batch)
		}
		rows, err := store.ListBatchIntakeItems(ctx, bad.batch)
		if err != nil || len(rows) != 0 {
			t.Fatalf("invalid graph persisted: %v %v", rows, err)
		}
	}
	// A persisted CLOSED/unmerged observation must wake a recheck, never B.
	pr.Closed, pr.ProviderState = true, "CLOSED"
	pr.UpdatedAt, pr.ObservedAt = time.Now().UTC(), time.Now().UTC()
	write()
	must(poller.Poll(ctx))
	closedHeld := held(openHeld.AttemptCount)

	// A completely new service/store starts with the same held plan.
	restart(nil)
	held(closedHeld.AttemptCount)
	preMergeSeq, err := store.LatestSeq(ctx)
	must(err)
	pr.Closed, pr.Merged, pr.ProviderState = false, true, "MERGED"
	pr.MergeCommitSHA = strings.Repeat("c", 40)
	pr.MergedAtProvider = time.Now().UTC()
	pr.ObservedAt, pr.UpdatedAt = pr.MergedAtProvider, pr.MergedAtProvider
	write()
	if beforePoll := item(plan[1].ID); beforePoll.Status != domain.BatchIntakePending || beforePoll.SessionID != nil || calls.count(plan[1].SpawnClientRequestID) != 0 {
		t.Fatalf("successor changed before committed merge CDC was delivered: %+v", beforePoll)
	}
	// Drive the actual durable CDC read. No manual service.Kick here.
	events, err := store.EventsAfter(ctx, preMergeSeq, 512)
	must(err)
	foundUpdate := false
	for _, event := range events {
		foundUpdate = foundUpdate || event.Type == cdc.EventPRUpdated
	}
	if !foundUpdate {
		t.Fatal("persisted merge did not emit PR update")
	}
	must(poller.Poll(ctx))
	linked := wait(func(row domain.BatchIntakeItem) bool {
		return row.Status == domain.BatchIntakeClaimed && row.SessionID != nil
	})
	if calls.count(plan[1].SpawnClientRequestID) != 1 {
		t.Fatal("exact merged prerequisite did not dispatch once")
	}
	bWorker := *linked.SessionID
	// Settle the fake worker using the actual report service and its wake.
	reports := reportsvc.New(reportsvc.Deps{Store: store, OnCreated: func(rec domain.ReportRecord) {
		if rec.State == domain.ReportDone {
			service.Kick()
		}
	}})
	_, err = reports.Create(ctx, reportsvc.CreateInput{SessionID: bWorker, State: domain.ReportDone, Note: "Synthetic B finished"})
	must(err)
	wait(func(row domain.BatchIntakeItem) bool { return row.Status == domain.BatchIntakeDone })
	quiet()

	// Replaying the same persisted merge event and approved plan on a new
	// epoch cannot replace the durable attempt or launch another worker.
	restart(&preMergeSeq)
	quiet()
	must(poller.Poll(ctx))
	quiet()
	must(poller.Poll(ctx))
	if _, err := service.Enqueue(ctx, batch, plan); err != nil {
		t.Fatal(err)
	}
	quiet()
	final := item(plan[1].ID)
	if final.Status != domain.BatchIntakeDone || final.SessionID == nil || *final.SessionID != bWorker ||
		final.AttemptCount != linked.AttemptCount || calls.count(plan[1].SpawnClientRequestID) != 1 {
		t.Fatalf("restart/replay changed durable successor: %+v", final)
	}
}
