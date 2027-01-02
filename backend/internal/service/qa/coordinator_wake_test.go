package qa

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

type wakeStore struct {
	workers []domain.SessionRecord
	prs     map[domain.SessionID][]domain.PullRequest
}

func (s wakeStore) ListAllSessions(context.Context) ([]domain.SessionRecord, error) {
	return s.workers, nil
}
func (s wakeStore) GetSession(_ context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	for _, w := range s.workers {
		if w.ID == id {
			return w, true, nil
		}
	}
	return domain.SessionRecord{}, false, nil
}
func (s wakeStore) ListPRsBySession(_ context.Context, id domain.SessionID) ([]domain.PullRequest, error) {
	return s.prs[id], nil
}

type wakeModes map[domain.SessionID]qacore.Mode

func (m wakeModes) QAMode(_ context.Context, worker domain.SessionRecord) qacore.Mode {
	return m[worker.ID]
}

type wakeTrigger struct {
	mu          sync.Mutex
	calls       []qaWake
	started     map[qaWake]bool
	draft       map[qaWake]bool
	launches    int
	reconciles  int
	entered     chan qaWake
	hold        chan struct{}
	active      int
	maxActive   int
	returned    chan qaWake
	holds       map[qaWake]chan struct{}
	busyWorkers map[domain.SessionID]bool
	busyEntered chan qaWake
}

func (s *wakeTrigger) ReconcileOrphans(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reconciles++
	return nil
}

func (s *wakeTrigger) ReconcileAvailableOrphans(ctx context.Context) (bool, error) {
	return false, s.ReconcileOrphans(ctx)
}

func (s *wakeTrigger) TriggerAvailable(ctx context.Context, worker domain.SessionID, pr string) (TriggerResult, bool, error) {
	s.mu.Lock()
	busy := s.busyWorkers[worker]
	s.mu.Unlock()
	if busy {
		if s.busyEntered != nil {
			select {
			case s.busyEntered <- qaWake{worker: worker, prURL: pr}:
			case <-ctx.Done():
				return TriggerResult{}, true, ctx.Err()
			}
		}
		return TriggerResult{}, false, nil
	}
	res, err := s.Trigger(ctx, worker, pr, domain.ReviewTriggerAuto)
	return res, true, err
}

func (s *wakeTrigger) Trigger(ctx context.Context, worker domain.SessionID, pr string, source domain.ReviewTriggerSource) (TriggerResult, error) {
	if source != domain.ReviewTriggerAuto || pr == "" {
		return TriggerResult{}, fmt.Errorf("wrong wake trigger")
	}
	key := qaWake{worker: worker, prURL: pr}
	s.mu.Lock()
	s.calls = append(s.calls, key)
	if s.draft[key] {
		s.mu.Unlock()
		return TriggerResult{}, ErrQAGateClosed
	}
	created := !s.started[key]
	if created {
		s.launches++
	}
	s.started[key] = true // fake the existing durable one-run admission
	hold := s.hold
	s.hold = nil
	if s.holds[key] != nil {
		hold = s.holds[key]
		delete(s.holds, key)
	}
	s.active++
	if s.active > s.maxActive {
		s.maxActive = s.active
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.active--
		s.mu.Unlock()
	}()
	if s.entered != nil {
		select {
		case s.entered <- key:
		case <-ctx.Done():
			return TriggerResult{}, ctx.Err()
		}
	}
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return TriggerResult{}, ctx.Err()
		}
	}
	if s.returned != nil {
		select {
		case s.returned <- key:
		case <-ctx.Done():
			return TriggerResult{}, ctx.Err()
		}
	}
	return TriggerResult{Created: created}, nil
}

func makeWakeEvent(kind cdc.EventType, worker, pr string) cdc.Event {
	field := "url"
	if kind == cdc.EventReviewRunUpdated {
		field = "pr"
	}
	return cdc.Event{Seq: 1, SessionID: worker, Type: kind, Payload: []byte(fmt.Sprintf(`{"%s":%q,"targetSha":"stale-hint","verdict":"unknown"}`, field, pr))}
}

func TestCoordinatorCDCWakeImmediateCoalescedAndRetained(t *testing.T) {
	store := wakeStore{workers: []domain.SessionRecord{{ID: "one", Kind: domain.KindWorker}}, prs: map[domain.SessionID][]domain.PullRequest{"one": {{URL: "pr-a"}, {URL: "pr-b"}}}}
	modes := wakeModes{"one": qacore.ModeAuto}
	svc := &wakeTrigger{started: make(map[qaWake]bool), entered: make(chan qaWake, 8), hold: make(chan struct{})}
	hold := svc.hold
	c := NewCoordinator(store, modes, svc, nil)
	c.interval = time.Hour // any starts before this must be event-driven
	bcast := cdc.NewBroadcaster()
	unsubscribe := bcast.Subscribe(c.Observe)
	defer unsubscribe()
	for range 100 {
		bcast.Publish(makeWakeEvent(cdc.EventPRUpdated, "one", "pr-a"))
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := c.Start(ctx)
	defer func() { cancel(); <-done }()
	wantCall := func(pr string) {
		t.Helper()
		select {
		case got := <-svc.entered:
			if got != (qaWake{worker: "one", prURL: pr}) {
				t.Fatalf("wake = %+v, want %s", got, pr)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no wake for %s", pr)
		}
	}
	wantCall("pr-a")
	// The first fake trigger is still held; CDC must return promptly and
	// retain another PR wake. A duplicate in the pending queue coalesces.
	for range 100 {
		bcast.Publish(makeWakeEvent(cdc.EventPRCreated, "one", "pr-b"))
	}
	close(hold)
	wantCall("pr-b")
	// A later replay may reevaluate the current head; the fake admission
	// models the real service's durable one-run deduplication.
	bcast.Publish(makeWakeEvent(cdc.EventReviewRunUpdated, "one", "pr-a"))
	wantCall("pr-a")
	cancel()
	<-done
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if len(svc.calls) != 3 || len(svc.started) != 2 || svc.launches != 2 || svc.reconciles != 0 {
		t.Fatalf("calls=%+v starts=%+v sweeps=%d", svc.calls, svc.started, svc.reconciles)
	}
}

func TestCoordinatorCDCWakeIgnoresUnrelatedAndIneligibleWorker(t *testing.T) {
	store := wakeStore{workers: []domain.SessionRecord{
		{ID: "auto", Kind: domain.KindWorker}, {ID: "manual", Kind: domain.KindWorker}, {ID: "off", Kind: domain.KindWorker},
		{ID: "terminated", Kind: domain.KindWorker, IsTerminated: true},
	}}
	svc := &wakeTrigger{started: make(map[qaWake]bool)}
	c := NewCoordinator(store, wakeModes{"auto": qacore.ModeAuto, "manual": qacore.ModeManual, "off": qacore.ModeOff, "terminated": qacore.ModeAuto}, svc, nil)
	for _, e := range []cdc.Event{
		makeWakeEvent(cdc.EventSessionUpdated, "auto", "unrelated"),
		makeWakeEvent(cdc.EventPRUpdated, "", "missing"),
		makeWakeEvent(cdc.EventPRUpdated, "auto", ""),
		{Seq: 1, SessionID: "auto", Type: cdc.EventPRUpdated, Payload: []byte("{")},
		makeWakeEvent(cdc.EventPRUpdated, "missing-worker", "pr"),
		makeWakeEvent(cdc.EventPRUpdated, "manual", "pr"),
		makeWakeEvent(cdc.EventPRUpdated, "off", "pr"),
		makeWakeEvent(cdc.EventPRUpdated, "terminated", "pr"),
		makeWakeEvent(cdc.EventPRSessionChanged, "auto", "current"),
	} {
		c.Observe(e)
	}
	c.runWakes(context.Background())
	if len(svc.calls) != 1 || svc.calls[0] != (qaWake{worker: "auto", prURL: "current"}) {
		t.Fatalf("calls=%+v", svc.calls)
	}
}

func TestCoordinatorCDCQueueOverflowUsesExistingRecoveryForAllPRs(t *testing.T) {
	store := wakeStore{workers: []domain.SessionRecord{{ID: "one", Kind: domain.KindWorker}}, prs: map[domain.SessionID][]domain.PullRequest{"one": {{URL: "pr-a"}, {URL: "pr-b"}}}}
	svc := &wakeTrigger{started: make(map[qaWake]bool)}
	c := NewCoordinator(store, wakeModes{"one": qacore.ModeAuto}, svc, nil)
	for n := range maxPendingQAWakes + 1 {
		c.Observe(makeWakeEvent(cdc.EventPRUpdated, "one", fmt.Sprintf("hint-%d", n)))
	}
	if len(c.pending) != maxPendingQAWakes || !c.overflow {
		t.Fatal("queue is not bounded with recovery flag")
	}
	c.runWakes(context.Background())
	if svc.reconciles != 1 || len(svc.calls) != 2 || svc.calls[0].prURL != "pr-a" || svc.calls[1].prURL != "pr-b" {
		t.Fatalf("overflow recovery calls=%+v sweeps=%d", svc.calls, svc.reconciles)
	}
}

func TestCoordinatorCDCReadySameHeadAfterDraft(t *testing.T) {
	key := qaWake{worker: "one", prURL: "pr-a"}
	store := wakeStore{workers: []domain.SessionRecord{{ID: "one", Kind: domain.KindWorker}}, prs: map[domain.SessionID][]domain.PullRequest{"one": {{URL: key.prURL}}}}
	modes := wakeModes{"one": qacore.ModeAuto}
	svc := &wakeTrigger{started: make(map[qaWake]bool), draft: map[qaWake]bool{key: true}}
	c := NewCoordinator(store, modes, svc, nil)
	// Same immutable H in both events. The payload is only a wake hint;
	// changing the committed PR state in the fake service opens the gate.
	head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	event := func(seq int64, state, ci string) cdc.Event {
		return cdc.Event{Seq: seq, SessionID: "one", Type: cdc.EventPRUpdated,
			Payload: []byte(fmt.Sprintf(`{"url":"pr-a","headSha":%q,"state":%q,"ci":%q}`, head, state, ci))}
	}
	c.Observe(event(1, "draft", "pending"))
	c.runWakes(context.Background())
	if svc.launches != 0 || len(svc.calls) != 1 {
		t.Fatal("draft must not launch even with a wake")
	}
	svc.draft[key] = false
	c.Observe(event(2, "open", "pending"))
	c.runWakes(context.Background())
	if svc.launches != 1 || len(svc.calls) != 2 {
		t.Fatal("Ready at unchanged H must launch without waiting for CI")
	}
	// Repeated Ready and CI completion wake the same PR but cannot reserve
	// a second pass in the existing durable service admission.
	c.Observe(event(3, "open", "pending"))
	c.Observe(event(4, "open", "passing"))
	c.runWakes(context.Background())
	if err := c.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	restarted := NewCoordinator(store, modes, svc, nil)
	if err := restarted.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if svc.launches != 1 || len(svc.calls) != 5 || svc.reconciles != 2 {
		t.Fatalf("same-head replay/recovery launched=%d calls=%+v sweeps=%d", svc.launches, svc.calls, svc.reconciles)
	}
}

func TestCoordinatorIndependentPRLaunchesBeforeSlowWorkerReturns(t *testing.T) {
	store := wakeStore{workers: []domain.SessionRecord{
		{ID: "a", Kind: domain.KindWorker}, {ID: "b", Kind: domain.KindWorker}, {ID: "c", Kind: domain.KindWorker},
	}, prs: map[domain.SessionID][]domain.PullRequest{
		"a": {{URL: "pr-a"}}, "b": {{URL: "pr-b"}}, "c": {{URL: "pr-c"}},
	}}
	modes := wakeModes{"a": qacore.ModeAuto, "b": qacore.ModeAuto, "c": qacore.ModeAuto}
	svc := &wakeTrigger{started: make(map[qaWake]bool), entered: make(chan qaWake, 16), returned: make(chan qaWake, 16), hold: make(chan struct{})}
	hold := svc.hold
	c := NewCoordinator(store, modes, svc, nil)
	c.interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := c.Start(ctx)
	defer func() { cancel(); <-done }()
	c.Observe(makeWakeEvent(cdc.EventPRUpdated, "a", "pr-a"))
	select {
	case got := <-svc.entered:
		if got.worker != "a" {
			t.Fatalf("first launch = %+v, want a", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no first launch")
	}
	// A is inside Trigger and cannot return until hold closes. B and C are
	// independent exact worker/PR wake hints. They must not wait for A.
	c.Observe(makeWakeEvent(cdc.EventPRUpdated, "b", "pr-b"))
	c.Observe(makeWakeEvent(cdc.EventPRUpdated, "c", "pr-c"))
	seen := map[domain.SessionID]bool{}
	watchdog := time.NewTimer(750 * time.Millisecond)
	defer watchdog.Stop()
	for len(seen) < 2 {
		select {
		case got := <-svc.returned:
			if got.worker != "b" && got.worker != "c" || seen[got.worker] {
				t.Fatalf("unexpected independent wake = %+v", got)
			}
			seen[got.worker] = true
		case <-watchdog.C:
			t.Fatalf("independent launch blocked behind A: received %v before release", seen)
		}
	}
	close(hold)
}

func TestCoordinatorParallelBoundAndSameWorkerDedup(t *testing.T) {
	a := qaWake{"a", "pr-a"}
	b := qaWake{"b", "pr-b"}
	cKey := qaWake{"c", "pr-c"}
	a2 := qaWake{"a", "pr-a2"}
	store := wakeStore{workers: []domain.SessionRecord{
		{ID: "a", Kind: domain.KindWorker}, {ID: "b", Kind: domain.KindWorker}, {ID: "c", Kind: domain.KindWorker},
	}}
	holdA, holdB := make(chan struct{}), make(chan struct{})
	svc := &wakeTrigger{started: make(map[qaWake]bool), entered: make(chan qaWake, 32), returned: make(chan qaWake, 32), holds: map[qaWake]chan struct{}{a: holdA, b: holdB}}
	c := NewCoordinator(store, wakeModes{"a": qacore.ModeAuto, "b": qacore.ModeAuto, "c": qacore.ModeAuto}, svc, nil)
	c.interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := c.Start(ctx)
	defer func() { cancel(); <-done }()
	emit := func(k qaWake) { c.Observe(makeWakeEvent(cdc.EventPRUpdated, string(k.worker), k.prURL)) }
	want := func(ch <-chan qaWake, k qaWake) {
		t.Helper()
		select {
		case got := <-ch:
			if got != k {
				t.Fatalf("got %+v want %+v", got, k)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("missing %+v", k)
		}
	}
	emit(a)
	want(svc.entered, a)
	emit(b)
	want(svc.entered, b)
	for range 100 {
		emit(a2)
		emit(cKey)
	}
	// Both launch slots are occupied by A/B; C and same-worker A2 remain
	// pending. After one slot is released only C can use it.
	close(holdB)
	want(svc.returned, b)
	want(svc.entered, cKey)
	want(svc.returned, cKey)
	close(holdA)
	want(svc.returned, a)
	want(svc.entered, a2)
	want(svc.returned, a2)
	// An event replay is permitted to re-evaluate but cannot duplicate the
	// existing durable reservation (modeled by the fake service).
	emit(cKey)
	want(svc.entered, cKey)
	want(svc.returned, cKey)
	cancel()
	<-done
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.maxActive != 2 || svc.launches != 4 || len(svc.started) != 4 || svc.active != 0 {
		t.Fatalf("max=%d launches=%d keys=%v active=%d", svc.maxActive, svc.launches, svc.started, svc.active)
	}
}

func TestCoordinatorOverflowRecoveryDoesNotWaitBehindHeldWorker(t *testing.T) {
	store := wakeStore{workers: []domain.SessionRecord{
		{ID: "a", Kind: domain.KindWorker}, {ID: "b", Kind: domain.KindWorker}, {ID: "c", Kind: domain.KindWorker},
	}, prs: map[domain.SessionID][]domain.PullRequest{"a": {{URL: "pr-a"}}, "b": {{URL: "pr-b"}}, "c": {{URL: "pr-c"}}}}
	svc := &wakeTrigger{started: make(map[qaWake]bool), entered: make(chan qaWake, 16), returned: make(chan qaWake, 16), hold: make(chan struct{})}
	holdA := svc.hold
	c := NewCoordinator(store, wakeModes{"a": qacore.ModeAuto, "b": qacore.ModeAuto, "c": qacore.ModeAuto}, svc, nil)
	c.interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := c.Start(ctx)
	defer func() { cancel(); <-done }()
	c.Observe(makeWakeEvent(cdc.EventPRUpdated, "a", "pr-a"))
	select {
	case got := <-svc.entered:
		if got.worker != "a" {
			t.Fatal(got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no held A")
	}
	// Install the exact state reached by a saturated Observe queue while A is
	// still held. Existing TestCoordinatorCDCQueueOverflowUsesExistingRecoveryForAllPRs
	// proves that Observe itself sets this state at its bounded limit.
	c.wakeMu.Lock()
	for i := range maxPendingQAWakes {
		c.pending[qaWake{"a", fmt.Sprintf("hint-%d", i)}] = struct{}{}
	}
	c.overflow = true
	c.wakeMu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	seen := map[domain.SessionID]bool{}
	watchdog := time.NewTimer(750 * time.Millisecond)
	defer watchdog.Stop()
	for len(seen) < 2 {
		select {
		case got := <-svc.returned:
			if got.worker != "b" && got.worker != "c" || seen[got.worker] {
				t.Fatalf("unexpected recovery ack %+v", got)
			}
			seen[got.worker] = true
		case <-watchdog.C:
			t.Fatalf("overflow recovery blocked behind A: received %v", seen)
		}
	}
	close(holdA)
	select {
	case got := <-svc.returned:
		if got.worker != "a" {
			t.Fatal(got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("A not returned")
	}
	// A may be evaluated again by the saved authoritative snapshot, not
	// launched again. The previous reservation must be retained.
	select {
	case got := <-svc.returned:
		if got.worker != "a" {
			t.Fatal(got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("A recovery replay not evaluated")
	}
	cancel()
	<-done
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.launches != 3 || svc.maxActive != 2 || svc.reconciles < 1 || svc.active != 0 {
		t.Fatalf("launches=%d max=%d reconcile=%d active=%d", svc.launches, svc.maxActive, svc.reconciles, svc.active)
	}
}

func TestCoordinatorParallelCancelDiscardsUnstartedWork(t *testing.T) {
	a, b, cKey := qaWake{"a", "pr-a"}, qaWake{"b", "pr-b"}, qaWake{"c", "pr-c"}
	store := wakeStore{workers: []domain.SessionRecord{{ID: "a", Kind: domain.KindWorker}, {ID: "b", Kind: domain.KindWorker}, {ID: "c", Kind: domain.KindWorker}}}
	svc := &wakeTrigger{started: make(map[qaWake]bool), entered: make(chan qaWake, 16), holds: map[qaWake]chan struct{}{a: make(chan struct{}), b: make(chan struct{})}}
	c := NewCoordinator(store, wakeModes{"a": qacore.ModeAuto, "b": qacore.ModeAuto, "c": qacore.ModeAuto}, svc, nil)
	c.interval = time.Hour
	ctx, cancel := context.WithCancel(context.Background())
	done := c.Start(ctx)
	defer func() { cancel(); <-done }()
	for _, k := range []qaWake{a, b} {
		c.Observe(makeWakeEvent(cdc.EventPRUpdated, string(k.worker), k.prURL))
		select {
		case got := <-svc.entered:
			if got != k {
				t.Fatal(got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("missing held worker")
		}
	}
	c.Observe(makeWakeEvent(cdc.EventPRUpdated, "c", "pr-c"))
	cancel()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("cancel did not join admitted calls")
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.started[cKey] || svc.launches != 2 || svc.active != 0 || svc.maxActive != 2 {
		t.Fatalf("late launch/active owner after cancel: %+v", svc.started)
	}
}

type availableOrphanStore struct {
	Store
	runs   map[string]domain.QARun
	order  []string
	failed []string
}

func (s *availableOrphanStore) ListRunningQARuns(context.Context) ([]domain.QARun, error) {
	var out []domain.QARun
	for _, id := range s.order {
		if r := s.runs[id]; r.Status == domain.ReviewRunRunning {
			out = append(out, r)
		}
	}
	return out, nil
}
func (s *availableOrphanStore) GetQARun(_ context.Context, id string) (domain.QARun, bool, error) {
	r, ok := s.runs[id]
	return r, ok, nil
}
func (s *availableOrphanStore) GetSession(_ context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	return domain.SessionRecord{ID: id}, true, nil
}
func (s *availableOrphanStore) FailQARun(_ context.Context, id, reason string, _ time.Time) (bool, error) {
	if reason != FailureLaunchInterrupted {
		return false, fmt.Errorf("unexpected orphan reason %s", reason)
	}
	r := s.runs[id]
	r.Status = domain.ReviewRunFailed
	s.runs[id] = r
	s.failed = append(s.failed, id)
	return true, nil
}
func TestReconcileAvailableOrphansSkipsManualHeldOwner(t *testing.T) {
	store := &availableOrphanStore{runs: map[string]domain.QARun{
		"a": {ID: "a", SessionID: "worker-a", Status: domain.ReviewRunRunning},
		"b": {ID: "b", SessionID: "worker-b", Status: domain.ReviewRunRunning},
	}, order: []string{"a", "b"}}
	svc := New(store)
	unlock := svc.lockWorker("worker-a") // same lock a real manual Trigger holds
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()
	type result struct {
		skipped bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		skipped, err := svc.ReconcileAvailableOrphans(context.Background())
		done <- result{skipped, err}
	}()
	select {
	case r := <-done:
		if r.err != nil || !r.skipped {
			t.Fatalf("skip result %+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("global orphan pass waited behind manual owner")
	}
	if store.runs["a"].Status != domain.ReviewRunRunning || store.runs["b"].Status != domain.ReviewRunFailed || len(store.failed) != 1 || store.failed[0] != "b" {
		t.Fatalf("wrong orphan result %+v", store.runs)
	}
	// A completes linking its actual live QA session before releasing its
	// worker lock. The deferred read must not classify it as interrupted.
	a := store.runs["a"]
	a.QASessionID = "qa-a"
	store.runs["a"] = a
	unlock()
	released = true
	skipped, err := svc.ReconcileAvailableOrphans(context.Background())
	if err != nil || skipped || store.runs["a"].Status != domain.ReviewRunRunning || len(store.failed) != 1 {
		t.Fatalf("linked owner lost: %+v skipped=%v err=%v", store.runs, skipped, err)
	}
}

func TestCoordinatorBusyManualOwnerRetriesWithoutBlockingOthers(t *testing.T) {
	a, b, cKey := qaWake{"a", "pr-a"}, qaWake{"b", "pr-b"}, qaWake{"c", "pr-c"}
	store := wakeStore{workers: []domain.SessionRecord{{ID: "a", Kind: domain.KindWorker}, {ID: "b", Kind: domain.KindWorker}, {ID: "c", Kind: domain.KindWorker}}}
	svc := &wakeTrigger{started: make(map[qaWake]bool), entered: make(chan qaWake, 32), returned: make(chan qaWake, 32), busyWorkers: map[domain.SessionID]bool{"a": true}, busyEntered: make(chan qaWake, 32)}
	c := NewCoordinator(store, wakeModes{"a": qacore.ModeAuto, "b": qacore.ModeAuto, "c": qacore.ModeAuto}, svc, nil)
	ticks := make(chan time.Time, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); c.runParallel(ctx, ticks, svc) }()
	defer func() { cancel(); <-done }()
	emit := func(k qaWake) { c.Observe(makeWakeEvent(cdc.EventPRUpdated, string(k.worker), k.prURL)) }
	want := func(ch <-chan qaWake, k qaWake) {
		t.Helper()
		select {
		case got := <-ch:
			if got != k {
				t.Fatalf("got %+v want %+v", got, k)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("missing %+v", k)
		}
	}
	emit(a)
	want(svc.busyEntered, a)
	emit(b)
	want(svc.returned, b)
	emit(cKey)
	want(svc.returned, cKey)
	svc.mu.Lock()
	if svc.started[a] {
		svc.mu.Unlock()
		t.Fatal("manual-owned target admitted")
	}
	delete(svc.busyWorkers, "a")
	svc.mu.Unlock()
	// Existing tick (not a new poller) retries the retained wake after the
	// external owner releases. There is no need to observe another PR update.
	ticks <- time.Now()
	want(svc.returned, a)
	cancel()
	<-done
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.launches != 3 || svc.active != 0 || svc.maxActive > 2 {
		t.Fatalf("launches=%d active=%d max=%d", svc.launches, svc.active, svc.maxActive)
	}
}

func TestTriggerAvailableRefusesHeldWorkerAndCanceledContext(t *testing.T) {
	// No store is needed: neither refusal may enter the locked body.
	svc := New(nil)
	unlock := svc.lockWorker("worker-a")
	released := false
	defer func() {
		if !released {
			unlock()
		}
	}()
	type result struct {
		started bool
		err     error
	}
	done := make(chan result, 1)
	go func() {
		_, started, err := svc.TriggerAvailable(context.Background(), "worker-a", "pr-a")
		done <- result{started, err}
	}()
	select {
	case r := <-done:
		if r.started || r.err != nil {
			t.Fatalf("held worker %+v", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("nonblocking trigger waited for manual lock")
	}
	unlock()
	released = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, started, err := svc.TriggerAvailable(ctx, "worker-a", "pr-a"); !started || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled available trigger: %v %v", started, err)
	}
}

type parallelSQLiteLinkStore struct {
	*sqlite.Store
	linked chan domain.QARun
}

func (s *parallelSQLiteLinkStore) SetQARunSession(ctx context.Context, id string, qaID domain.SessionID) (bool, error) {
	applied, err := s.Store.SetQARunSession(ctx, id, qaID)
	if err != nil || !applied {
		return applied, err
	}
	run, found, err := s.GetQARun(ctx, id)
	if err != nil {
		return false, err
	}
	if !found || run.QASessionID != qaID {
		return false, fmt.Errorf("QA session link not persisted for %s", id)
	}
	s.linked <- run // bounded synthetic fixture, after the actual durable write
	return true, nil
}

type parallelSQLiteLauncher struct {
	store             *sqlite.Store
	held              domain.SessionID
	release           <-chan struct{}
	entered           chan domain.QARun
	mu                sync.Mutex
	calls             map[domain.SessionID]int
	active, maxActive int
}

func (l *parallelSQLiteLauncher) Launch(ctx context.Context, run domain.QARun) (domain.SessionID, error) {
	l.mu.Lock()
	l.calls[run.SessionID]++
	l.active++
	if l.active > l.maxActive {
		l.maxActive = l.active
	}
	l.mu.Unlock()
	defer func() { l.mu.Lock(); l.active--; l.mu.Unlock() }()
	select {
	case l.entered <- run:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if run.SessionID == l.held {
		select {
		case <-l.release:
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	worker, found, err := l.store.GetSession(ctx, run.SessionID)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("worker not found: %s", run.SessionID)
	}
	now := time.Now().UTC()
	rec, err := l.store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: worker.ProjectID, Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		ReviewOnly: true, Metadata: domain.SessionMetadata{Branch: "qa/" + run.ID, WorkspacePath: "/ws/qa/" + run.ID, TaskRole: domain.TaskRoleQA},
		CreatedAt: now, UpdatedAt: now,
	})
	return rec.ID, err
}

type parallelSQLiteSHA func(context.Context, domain.SessionRecord, string) (bool, error)

func (f parallelSQLiteSHA) CommitExists(ctx context.Context, w domain.SessionRecord, sha string) (bool, error) {
	return f(ctx, w, sha)
}

func seedParallelSQLiteWorker(t *testing.T, store *sqlite.Store, n int, reviewOnly bool) (domain.SessionRecord, domain.PullRequest) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	rec, err := store.CreateSession(ctx, domain.SessionRecord{
		ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, ReviewOnly: reviewOnly,
		Metadata:  domain.SessionMetadata{Branch: fmt.Sprintf("feat/%d", n), WorkspacePath: fmt.Sprintf("/ws/%d", n)},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatal(err)
	}
	pr := domain.PullRequest{
		URL: fmt.Sprintf("https://github.com/example/repo/pull/%d", n), SessionID: rec.ID, Number: n, Title: "isolated QA fixture",
		HeadSHA: fmt.Sprintf("%040x", n), BaseSHA: fmt.Sprintf("%040x", 1),
		Provider: "github", Host: "github.com", Repo: "example/repo", ProviderID: fmt.Sprintf("fixture-%d", n),
		Mergeability: domain.MergeBlocked, ObservedAt: now, UpdatedAt: now, LastSeenAt: now,
	}
	persistParallelSQLitePR(t, store, pr)
	return rec, pr
}

func persistParallelSQLitePR(t *testing.T, store *sqlite.Store, pr domain.PullRequest) {
	t.Helper()
	ctx := context.Background()
	if err := store.WriteSCMObservation(ctx, pr, nil, nil, nil, nil, ports.ReviewWritePreserve); err != nil {
		t.Fatal(err)
	}
	if err := store.TouchPRSeen(ctx, pr.URL, pr.LastSeenAt); err != nil {
		t.Fatal(err)
	}
}

func TestCoordinatorSQLiteParallelAdmission(t *testing.T) {
	for _, manual := range []bool{false, true} {
		name := "auto-held"
		if manual {
			name = "manual-held"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			store := sqlitetest.MustOpenAt(t, dir)
			if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RegisteredAt: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
			a, ap := seedParallelSQLiteWorker(t, store, 11, false)
			b, bp := seedParallelSQLiteWorker(t, store, 12, false)
			cRec, cp := seedParallelSQLiteWorker(t, store, 13, false)
			modes := wakeModes{a.ID: qacore.ModeAuto, b.ID: qacore.ModeAuto, cRec.ID: qacore.ModeAuto}
			linked := &parallelSQLiteLinkStore{Store: store, linked: make(chan domain.QARun, 16)}
			release := make(chan struct{})
			launcher := &parallelSQLiteLauncher{store: store, held: a.ID, release: release, entered: make(chan domain.QARun, 16), calls: make(map[domain.SessionID]int)}
			checker := parallelSQLiteSHA(func(_ context.Context, _ domain.SessionRecord, sha string) (bool, error) { return len(sha) == 40, nil })
			svc := New(linked, WithMode(modes), WithLauncher(launcher), WithSHAChecker(checker))
			coordinator := NewCoordinator(store, modes, svc, nil)
			coordinator.interval = time.Hour
			runCtx, cancel := context.WithCancel(ctx)
			done := coordinator.Start(runCtx)
			manualCtx, manualCancel := context.WithCancel(ctx)
			manualDone := make(chan error, 1)
			var released sync.Once
			releaseA := func() { released.Do(func() { close(release) }) }
			defer func() {
				cancel()
				manualCancel()
				releaseA()
				<-done
				if manual {
					<-manualDone
				}
			}()
			emit := func(w domain.SessionRecord, p domain.PullRequest) {
				coordinator.Observe(makeWakeEvent(cdc.EventPRUpdated, string(w.ID), p.URL))
			}
			if manual {
				go func() {
					_, err := svc.Trigger(manualCtx, a.ID, ap.URL, domain.ReviewTriggerManual)
					manualDone <- err
					close(manualDone)
				}()
			} else {
				emit(a, ap)
			}
			watchdog := func(ch <-chan domain.QARun, w domain.SessionRecord, p domain.PullRequest) domain.QARun {
				t.Helper()
				select {
				case run := <-ch:
					if run.SessionID != w.ID || run.PRURL != p.URL || run.TargetSHA != p.HeadSHA {
						t.Fatalf("wrong exact run %+v", run)
					}
					return run
				case <-time.After(5 * time.Second):
					t.Fatalf("no durable QA progress for %s", w.ID)
					return domain.QARun{}
				}
			}
			arun := watchdog(launcher.entered, a, ap)
			// The real store has reserved A before fake Launch; no linked child
			// exists yet. The available orphan pass must not call it interrupted.
			before, found, err := store.GetQARun(ctx, arun.ID)
			if err != nil || !found || before.Status != domain.ReviewRunRunning || before.QASessionID != "" {
				t.Fatalf("first reservation %+v %v %v", before, found, err)
			}
			for range 20 {
				emit(a, ap)
				emit(b, bp)
			}
			watchdog(launcher.entered, b, bp)
			br := watchdog(linked.linked, b, bp)
			if br.QASessionID == "" {
				t.Fatal("B not durably linked")
			}
			// C is recovered from authoritative enumeration, not a C event.
			// Simulate the exact bounded overflow state while A is still held.
			coordinator.wakeMu.Lock()
			coordinator.pending = make(map[qaWake]struct{})
			for i := range maxPendingQAWakes {
				coordinator.pending[qaWake{a.ID, fmt.Sprintf("hint-%d", i)}] = struct{}{}
			}
			coordinator.overflow = true
			coordinator.wakeMu.Unlock()
			select {
			case coordinator.wake <- struct{}{}:
			default:
			}
			cr := watchdog(launcher.entered, cRec, cp)
			cl := watchdog(linked.linked, cRec, cp)
			if cl.QASessionID == "" || cl.ID != cr.ID {
				t.Fatal("C not durably linked")
			}
			still, found, err := store.GetQARun(ctx, arun.ID)
			if err != nil || !found || still.Status != domain.ReviewRunRunning || still.QASessionID != "" {
				t.Fatalf("held A falsely reconciled %+v %v", still, err)
			}
			if manual {
				// External manual A is not coordinator-owned. Cancel must join
				// only admitted coordinator calls while A is still held.
				cancel()
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("coordinator cancel waited on manual A")
				}
			}
			releaseA()
			al := watchdog(linked.linked, a, ap)
			if al.ID != arun.ID || al.QASessionID == "" {
				t.Fatal("A link did not preserve original reservation")
			}
			if manual {
				if err := <-manualDone; err != nil {
					t.Fatal(err)
				}
			}
			cancel()
			<-done
			for _, pair := range []struct {
				w domain.SessionRecord
				p domain.PullRequest
			}{{a, ap}, {b, bp}, {cRec, cp}} {
				res, available, err := svc.TriggerAvailable(ctx, pair.w.ID, pair.p.URL)
				if err != nil || !available || res.Created {
					t.Fatalf("same-head replay %+v %v %v", res, available, err)
				}
				runs, err := store.ListQARunsBySession(ctx, pair.w.ID)
				if err != nil || len(runs) != 1 || runs[0].QASessionID == "" || runs[0].TargetSHA != pair.p.HeadSHA {
					t.Fatalf("durable duplicate or stale %+v %v", runs, err)
				}
			}
			launcher.mu.Lock()
			if launcher.calls[a.ID] != 1 || launcher.calls[b.ID] != 1 || launcher.calls[cRec.ID] != 1 || launcher.maxActive != 2 || launcher.active != 0 {
				t.Errorf("launch bound/dedup %+v max=%d active=%d", launcher.calls, launcher.maxActive, launcher.active)
			}
			launcher.mu.Unlock()
			if err := store.Close(); err != nil {
				t.Fatal(err)
			}
			reopened, err := sqlite.OpenPreMigrated(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			next := New(reopened, WithMode(modes), WithLauncher(launcher), WithSHAChecker(checker))
			for _, pair := range []struct {
				w domain.SessionRecord
				p domain.PullRequest
			}{{a, ap}, {b, bp}, {cRec, cp}} {
				res, available, err := next.TriggerAvailable(ctx, pair.w.ID, pair.p.URL)
				if err != nil || !available || res.Created || res.Run.QASessionID == "" {
					t.Fatalf("reopened same-head replay %+v %v %v", res, available, err)
				}
			}
			launcher.mu.Lock()
			defer launcher.mu.Unlock()
			if launcher.calls[a.ID] != 1 || launcher.calls[b.ID] != 1 || launcher.calls[cRec.ID] != 1 {
				t.Fatalf("reopen relaunched %+v", launcher.calls)
			}
		})
	}
}

func TestTriggerAvailableSQLiteRetainsEligibilityFences(t *testing.T) {
	ctx := context.Background()
	store := sqlitetest.MustOpenAt(t, t.TempDir())
	if err := store.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/tmp/mer", RegisteredAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	stale, sp := seedParallelSQLiteWorker(t, store, 21, false)
	closed, clp := seedParallelSQLiteWorker(t, store, 22, false)
	role, rp := seedParallelSQLiteWorker(t, store, 23, true)
	foreign, _ := seedParallelSQLiteWorker(t, store, 24, false)
	unknown, up := seedParallelSQLiteWorker(t, store, 25, false)
	clp.Closed = true
	persistParallelSQLitePR(t, store, clp)
	up.Mergeability = domain.MergeUnknown
	persistParallelSQLitePR(t, store, up)
	modes := wakeModes{stale.ID: qacore.ModeAuto, closed.ID: qacore.ModeAuto, role.ID: qacore.ModeAuto, foreign.ID: qacore.ModeAuto, unknown.ID: qacore.ModeAuto}
	launcher := &parallelSQLiteLauncher{store: store, entered: make(chan domain.QARun, 16), calls: make(map[domain.SessionID]int)}
	checker := parallelSQLiteSHA(func(_ context.Context, w domain.SessionRecord, sha string) (bool, error) {
		if w.ID == stale.ID {
			if sha != sp.HeadSHA {
				t.Fatalf("unexpected stale probe %s", sha)
			}
			sp.HeadSHA = fmt.Sprintf("%040x", 26)
			sp.ObservedAt = time.Now().UTC()
			sp.LastSeenAt = sp.ObservedAt
			sp.UpdatedAt = sp.ObservedAt
			persistParallelSQLitePR(t, store, sp)
		}
		return true, nil
	})
	svc := New(store, WithMode(modes), WithLauncher(launcher), WithSHAChecker(checker))
	for _, tc := range []struct {
		w domain.SessionRecord
		p domain.PullRequest
	}{{stale, sp}, {closed, clp}, {role, rp}, {foreign, rp}, {unknown, up}} {
		res, available, err := svc.TriggerAvailable(ctx, tc.w.ID, tc.p.URL)
		if err == nil || !available || res.Created {
			t.Fatalf("ineligible exact target admitted %+v %v %v", res, available, err)
		}
		runs, err := store.ListQARunsBySession(ctx, tc.w.ID)
		if err != nil || len(runs) != 0 {
			t.Fatalf("ineligible target got durable run %+v %v", runs, err)
		}
	}
	launcher.mu.Lock()
	defer launcher.mu.Unlock()
	if len(launcher.calls) != 0 {
		t.Fatalf("ineligible launch %+v", launcher.calls)
	}
}
