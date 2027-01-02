package qa

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/cdc"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	qacore "github.com/aoagents/agent-orchestrator/backend/internal/qa"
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
	mu         sync.Mutex
	calls      []qaWake
	started    map[qaWake]bool
	draft      map[qaWake]bool
	launches   int
	reconciles int
	entered    chan qaWake
	hold       chan struct{}
}

func (s *wakeTrigger) ReconcileOrphans(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reconciles++
	return nil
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
	s.mu.Unlock()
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
