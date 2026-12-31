package qaqueue

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

const (
	intakeBatch   = "batch-688"
	intakeProject = "project-688"
)

var intakeNow = time.Date(2026, time.December, 29, 12, 0, 0, 0, time.UTC)

func hostOf(os string) fakeHost {
	for _, h := range fakeHosts() {
		if h.OS == os {
			return h
		}
	}
	return fakeHost{}
}

func intakePlan(tasks []synthTask) []domain.BatchIntakeItem {
	items := make([]domain.BatchIntakeItem, 0, len(tasks))
	for _, task := range tasks {
		var needs []domain.TaskDependency
		for _, id := range task.Requires {
			needs = append(needs, domain.TaskDependency{TaskID: id, Requires: domain.CriterionPRMerged})
		}
		items = append(items, domain.BatchIntakeItem{
			ID:                   domain.BatchIntakeItemID(task.ID),
			BatchID:              intakeBatch,
			ProjectID:            intakeProject,
			SpawnClientRequestID: task.Issue,
			Prompt:               "Do " + task.Issue,
			Status:               domain.BatchIntakePending,
			CreatedAt:            intakeNow,
			UpdatedAt:            intakeNow,
			Plan: &domain.BatchIntakePlanFacts{
				Repository:   "demo/repo",
				Revision:     "r1",
				Harness:      task.Harness,
				AllowedHosts: []string{hostOf(task.OS).ID},
				Needs:        needs,
				SpawnIssue:   task.Issue,
				Heavy:        task.Heavy,
			},
		})
	}
	return items
}

func openIntakeStore(t *testing.T) (*sqlite.Store, string) {
	t.Helper()
	dir := t.TempDir()
	store, err := sqlitetest.Open(dir)
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	err = store.UpsertProject(context.Background(), domain.ProjectRecord{ID: intakeProject, Path: dir, RegisteredAt: intakeNow})
	if err != nil {
		t.Fatalf("seed project: %v", err)
	}
	return store, dir
}

func reopenIntakeStore(t *testing.T, store *sqlite.Store, dir string) *sqlite.Store {
	t.Helper()
	if err := store.Close(); err != nil {
		t.Fatalf("close store: %v", err)
	}
	reopened, err := sqlite.OpenPreMigrated(dir)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	return reopened
}

func newIntakeSession(t *testing.T, store *sqlite.Store) domain.SessionID {
	t.Helper()
	record, err := store.CreateSession(context.Background(), domain.SessionRecord{
		ProjectID: intakeProject,
		Kind:      domain.KindWorker,
		Harness:   domain.HarnessClaudeCode,
		Activity:  domain.Activity{State: domain.ActivityActive, LastActivityAt: intakeNow},
		Metadata:  domain.SessionMetadata{Branch: "qaqueue/688", WorkspacePath: "/ws"},
		CreatedAt: intakeNow,
		UpdatedAt: intakeNow,
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}
	return record.ID
}

func assertDurablePlan(t *testing.T, store *sqlite.Store, plan []domain.BatchIntakeItem) []domain.BatchIntakeItem {
	t.Helper()
	rows, err := store.ListBatchIntakeItems(context.Background(), intakeBatch)
	if err != nil || len(rows) != 150 {
		t.Fatalf("rows=%d err=%v, want 150", len(rows), err)
	}
	for i, row := range rows {
		if row.ID != plan[i].ID || row.Status != domain.BatchIntakePending || row.AttemptCount != 0 || !reflect.DeepEqual(row.Plan, plan[i].Plan) {
			t.Fatalf("row %d = %s/%s attempt=%d plan=%+v, want %s pending with its submitted facts", i, row.ID, row.Status, row.AttemptCount, row.Plan, plan[i].ID)
		}
	}
	return rows
}

func TestDuplicateSubmissionsKeepOneRowPerTask(t *testing.T) {
	store, _ := openIntakeStore(t)
	ctx := context.Background()
	plan := intakePlan(synthTasks())

	returned, err := store.EnqueueBatchIntake(ctx, plan)
	if err != nil || len(returned) != 150 {
		t.Fatalf("first enqueue: n=%d err=%v", len(returned), err)
	}
	forged := slices.Clone(plan)
	for i := range forged {
		forged[i].ID = domain.BatchIntakeItemID("forged-" + string(plan[i].ID))
		forged[i].Plan = &domain.BatchIntakePlanFacts{Repository: "demo/repo", Revision: "r1", Harness: "other", AllowedHosts: []string{"linux-1", "mac-1", "win-1"}, Heavy: true}
	}
	for round, replay := range [][]domain.BatchIntakeItem{plan, forged} {
		returned, err := store.EnqueueBatchIntake(ctx, replay)
		if err != nil || len(returned) != 150 {
			t.Fatalf("replay %d: n=%d err=%v", round, len(returned), err)
		}
		for i, item := range returned {
			if item.ID != plan[i].ID || !reflect.DeepEqual(item.Plan, plan[i].Plan) {
				t.Fatalf("replay %d returned row %d as %s with plan %+v, want %s with its stored facts", round, i, item.ID, item.Plan, plan[i].ID)
			}
		}
		byHost := map[string]int{}
		for _, row := range assertDurablePlan(t, store, plan) {
			if row.Plan == nil || len(row.Plan.AllowedHosts) != 1 {
				t.Fatalf("replay %d: stored row %s needs exactly one allowed host, got plan %+v", round, row.ID, row.Plan)
			}
			byHost[row.Plan.AllowedHosts[0]]++
		}
		if want := map[string]int{"linux-1": 51, "mac-1": 51, "win-1": 48}; !maps.Equal(byHost, want) {
			t.Fatalf("replay %d: stored host counts %v, want %v", round, byHost, want)
		}
	}
	rollup, err := store.BatchIntakeRollup(ctx, intakeBatch)
	if err != nil || rollup != (domain.BatchIntakeRollup{Pending: 150}) {
		t.Fatalf("rollup = %+v err=%v", rollup, err)
	}
}

func TestStoredDependenciesHoldTheGateAfterReplayAndReopen(t *testing.T) {
	store, dir := openIntakeStore(t)
	ctx := context.Background()
	plan := intakePlan(synthTasks())
	if _, err := store.EnqueueBatchIntake(ctx, plan); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	dropped := slices.Clone(plan)
	for i := range dropped {
		dropped[i].Plan = &domain.BatchIntakePlanFacts{Repository: "demo/repo", Revision: "r1", Harness: dropped[i].Plan.Harness, AllowedHosts: dropped[i].Plan.AllowedHosts}
	}
	if _, err := store.EnqueueBatchIntake(ctx, dropped); err != nil {
		t.Fatalf("replay without dependencies: %v", err)
	}
	rows := assertDurablePlan(t, reopenIntakeStore(t, store, dir), plan)

	var started []string
	held := map[string]domain.TaskDependency{}
	firstNeed := map[string]string{}
	for _, row := range rows {
		if len(row.Plan.Needs) > 0 {
			firstNeed[string(row.ID)] = row.Plan.Needs[0].TaskID
		}
		hold, ok := domain.StartUnlessHeld(row.Plan.Needs, func(string, domain.TaskCriterion) bool { return false }, func() { started = append(started, string(row.ID)) })
		if !ok {
			held[string(row.ID)] = hold
		}
	}
	if len(started) != 50 || len(held) != 100 {
		t.Fatalf("started=%d held=%d, want 50 and 100", len(started), len(held))
	}
	if want := map[string]int{"linux": 17, "macos": 17, "windows": 16}; !maps.Equal(byOS(started), want) {
		t.Fatalf("started by OS %v, want %v", byOS(started), want)
	}
	var heldIDs []string
	for id, hold := range held {
		heldIDs = append(heldIDs, id)
		if hold.TaskID != firstNeed[id] {
			t.Fatalf("%s held on %s, want its first stored dependency %s", id, hold.TaskID, firstNeed[id])
		}
	}
	if want := map[string]int{"linux": 34, "macos": 34, "windows": 32}; !maps.Equal(byOS(heldIDs), want) {
		t.Fatalf("held by OS %v, want %v", byOS(heldIDs), want)
	}
	for _, confirmed := range []bool{false, true} {
		released := 0
		for _, row := range rows {
			if _, ok := domain.StartUnlessHeld(row.Plan.Needs, func(string, domain.TaskCriterion) bool { return confirmed }, func() { released++ }); ok {
				continue
			}
			if confirmed {
				t.Fatalf("%s still held with every dependency confirmed", row.ID)
			}
		}
		if want := map[bool]int{false: 50, true: 150}[confirmed]; released != want {
			t.Fatalf("confirmed=%v: released=%d, want %d", confirmed, released, want)
		}
	}
}

func TestBatchSurvivesReconnectAndStaleAttemptCannotComplete(t *testing.T) {
	store, dir := openIntakeStore(t)
	ctx := context.Background()
	plan := intakePlan(synthTasks())
	if _, err := store.EnqueueBatchIntake(ctx, plan); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	var claims []domain.BatchIntakeItem
	for range 5 {
		item, ok, err := store.ClaimNextBatchIntakeItem(ctx, intakeNow, intakeNow.Add(time.Minute))
		if err != nil || !ok || item.ID != plan[len(claims)].ID || item.AttemptCount != 1 {
			t.Fatalf("claim %d: ok=%v id=%s attempt=%d err=%v", len(claims), ok, item.ID, item.AttemptCount, err)
		}
		claims = append(claims, item)
	}
	for _, item := range claims[:3] {
		if applied, err := store.CompleteBatchIntakeItem(ctx, item.ID, item.AttemptCount, newIntakeSession(t, store), intakeNow); err != nil || !applied {
			t.Fatalf("complete %s: applied=%v err=%v", item.ID, applied, err)
		}
	}
	if applied, err := store.FailBatchIntakeItem(ctx, claims[3].ID, claims[3].AttemptCount, "capability mismatch: host lacks the harness", intakeNow); err != nil || !applied {
		t.Fatalf("fail %s: applied=%v err=%v", claims[3].ID, applied, err)
	}

	store = reopenIntakeStore(t, store, dir)
	rollup, err := store.BatchIntakeRollup(ctx, intakeBatch)
	if want := (domain.BatchIntakeRollup{Pending: 145, Claimed: 1, Done: 3, Failed: 1}); err != nil || rollup != want {
		t.Fatalf("after reconnect: rollup = %+v err=%v, want %+v", rollup, err, want)
	}
	kept, ok, err := store.GetBatchIntakeItem(ctx, claims[4].ID)
	if err != nil || !ok || kept.Status != domain.BatchIntakeClaimed || kept.AttemptCount != 1 || kept.LeaseExpiresAt == nil {
		t.Fatalf("claimed row after reconnect = %s attempt=%d ok=%v err=%v", kept.Status, kept.AttemptCount, ok, err)
	}

	afterRestart := intakeNow.Add(2 * time.Minute)
	// An expired lease is not proof of no effect: the row stays claimed
	// until the explicitly confirmed no-effect release returns it to
	// pending, and only then is it retried as attempt two.
	if n, err := store.CountClaimedBatchIntakeItems(ctx); err != nil || n != 1 {
		t.Fatalf("claimed count after reconnect = %d err=%v, want the expired lease held", n, err)
	}
	held, ok, err := store.GetBatchIntakeItem(ctx, claims[4].ID)
	if err != nil || !ok || held.Status != domain.BatchIntakeClaimed || held.AttemptCount != 1 {
		t.Fatalf("expired lease must stay claimed: %#v ok=%v err=%v", held, ok, err)
	}
	if released, err := store.ReleaseBatchIntakeItem(ctx, held.ID, held.AttemptCount, "lease expired without confirmed effect", afterRestart); err != nil || !released {
		t.Fatalf("explicit no-effect release: %v %v", released, err)
	}
	if n, err := store.CountClaimedBatchIntakeItems(ctx); err != nil || n != 0 {
		t.Fatalf("claimed count after explicit release = %d err=%v, want zero", n, err)
	}
	current, ok, err := store.ClaimNextBatchIntakeItem(ctx, afterRestart, afterRestart.Add(time.Minute))
	if err != nil || !ok || current.ID != claims[4].ID || current.AttemptCount != 2 {
		t.Fatalf("expired lease: ok=%v id=%s attempt=%d err=%v, want %s as attempt 2", ok, current.ID, current.AttemptCount, err, claims[4].ID)
	}
	session := newIntakeSession(t, store)
	for _, attempt := range []int64{claims[4].AttemptCount, 0} {
		if applied, err := store.CompleteBatchIntakeItem(ctx, current.ID, attempt, session, afterRestart); err != nil || applied {
			t.Fatalf("stale attempt %d completed the row: applied=%v err=%v", attempt, applied, err)
		}
		if applied, err := store.FailBatchIntakeItem(ctx, current.ID, attempt, "late failure", afterRestart); err != nil || applied {
			t.Fatalf("stale attempt %d failed the row: applied=%v err=%v", attempt, applied, err)
		}
	}
	if applied, err := store.CompleteBatchIntakeItem(ctx, current.ID, current.AttemptCount, session, afterRestart); err != nil || !applied {
		t.Fatalf("current attempt: applied=%v err=%v", applied, err)
	}
	if applied, err := store.CompleteBatchIntakeItem(ctx, current.ID, current.AttemptCount, session, afterRestart); err != nil || applied {
		t.Fatalf("settled row settled twice: applied=%v err=%v", applied, err)
	}

	rows, err := store.ListBatchIntakeItems(ctx, intakeBatch)
	if err != nil || len(rows) != 150 {
		t.Fatalf("rows=%d err=%v, want 150", len(rows), err)
	}
	for i, row := range rows {
		if !reflect.DeepEqual(row.Plan, plan[i].Plan) {
			t.Fatalf("row %s lost or changed its facts: %+v", row.ID, row.Plan)
		}
		want := domain.BatchIntakePending
		switch {
		case i < 4:
			want = []domain.BatchIntakeStatus{domain.BatchIntakeDone, domain.BatchIntakeDone, domain.BatchIntakeDone, domain.BatchIntakeFailed}[i]
		case i == 4:
			want = domain.BatchIntakeDone
		}
		if row.ID != plan[i].ID || row.Status != want {
			t.Fatalf("row %d = %s/%s, want %s", i, row.ID, row.Status, want)
		}
	}
	rollup, err = store.BatchIntakeRollup(ctx, intakeBatch)
	if want := (domain.BatchIntakeRollup{Pending: 145, Done: 4, Failed: 1}); err != nil || rollup != want {
		t.Fatalf("final rollup = %+v err=%v, want %+v", rollup, err, want)
	}
}

func TestSettledBatchIsTerminalUnderClaimAndReplay(t *testing.T) {
	store, dir := openIntakeStore(t)
	ctx := context.Background()
	plan := intakePlan(synthTasks())
	if _, err := store.EnqueueBatchIntake(ctx, plan); err != nil {
		t.Fatalf("enqueue: %v", err)
	}

	at := intakeNow
	for i := range plan {
		at = at.Add(time.Second)
		item, ok, err := store.ClaimNextBatchIntakeItem(ctx, at, at.Add(time.Minute))
		if err != nil || !ok || item.ID != plan[i].ID || item.AttemptCount != 1 {
			t.Fatalf("claim %d: ok=%v id=%s attempt=%d err=%v, want %s once in stored order", i, ok, item.ID, item.AttemptCount, err, plan[i].ID)
		}
		if applied, err := store.CompleteBatchIntakeItem(ctx, item.ID, item.AttemptCount, newIntakeSession(t, store), at); err != nil || !applied {
			t.Fatalf("complete %s: applied=%v err=%v", item.ID, applied, err)
		}
	}

	settled, err := store.ListBatchIntakeItems(ctx, intakeBatch)
	if err != nil || len(settled) != 150 {
		t.Fatalf("settled rows before replay: n=%d err=%v, want 150", len(settled), err)
	}
	if _, ok, err := store.ClaimNextBatchIntakeItem(ctx, at.Add(time.Hour), at.Add(2*time.Hour)); err != nil || ok {
		t.Fatalf("claim of a settled batch: ok=%v err=%v, want nothing claimable", ok, err)
	}
	if _, err := store.EnqueueBatchIntake(ctx, plan); err != nil {
		t.Fatalf("replay of a settled plan: %v", err)
	}

	store = reopenIntakeStore(t, store, dir)
	rows, err := store.ListBatchIntakeItems(ctx, intakeBatch)
	if err != nil || len(rows) != 150 {
		t.Fatalf("rows after replay: n=%d err=%v, want 150", len(rows), err)
	}
	if rollup, err := store.BatchIntakeRollup(ctx, intakeBatch); err != nil || rollup != (domain.BatchIntakeRollup{Done: 150}) {
		t.Fatalf("settled rollup after replay = %+v err=%v, want 150 done", rollup, err)
	}
	for i, row := range rows {
		if !reflect.DeepEqual(row, settled[i]) {
			t.Fatalf("row %s changed across replay and reopen: before %+v, after %+v", row.ID, settled[i], row)
		}
	}
	if _, ok, err := store.ClaimNextBatchIntakeItem(ctx, at.Add(3*time.Hour), at.Add(4*time.Hour)); err != nil || ok {
		t.Fatalf("claim after replay and reopen: ok=%v err=%v, want still nothing claimable", ok, err)
	}
}
