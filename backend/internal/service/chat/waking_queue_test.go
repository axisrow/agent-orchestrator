package chat_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
)

func wakingQueueHarness(t *testing.T, fail bool) (*harness, *chatsvc.Service, *fakeConversation, <-chan struct{}, func()) {
	t.Helper()
	h, old := settledHibernationHarness(t, domain.TurnStateCompleted)
	ctx := context.Background()
	if slept, err := h.svc.HibernateChat(ctx, testSession); err != nil || !slept {
		t.Fatalf("hibernate = %v, %v", slept, err)
	}
	resumed := newFakeConversation()
	resumed.turnSeq = 1
	var nextID atomic.Int32
	svc := chatsvc.New(chatsvc.Options{
		Store: h.st, Reader: fullSnapshotReader(h.st), Sessions: h.st,
		Drivers:  fakeRegistry{driver: fakeDriver{conv: resumed}},
		Activity: h.activity, Log: slog.New(slog.DiscardHandler), Now: h.now,
		NewID: func() string { return fmt.Sprintf("waking-queue-%d", nextID.Add(1)) },
	})
	markerCleared, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(func() {
		unblock()
		wait, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = svc.WaitForWake(wait, testSession)
		_ = svc.Stop(wait, testSession)
	})
	svc.SetWakeCallback(func(ctx context.Context, id domain.SessionID) error {
		rec, found, err := h.st.GetSession(ctx, id)
		if err != nil || !found || rec.HibernatedAt == nil {
			return fmt.Errorf("read sleeping session: found=%v err=%w", found, err)
		}
		cleared, err := h.st.SetSessionHibernated(ctx, id, rec.Revision, nil)
		if err != nil || !cleared {
			return fmt.Errorf("clear hibernation: applied=%v err=%w", cleared, err)
		}
		close(markerCleared)
		select {
		case <-release:
		case <-ctx.Done():
			return ctx.Err()
		}
		if fail {
			return errors.New("synthetic native resume refusal")
		}
		_, err = svc.Start(ctx, chatsvc.StartConfig{
			SessionID: id, ProjectID: testProject, Harness: domain.HarnessCodex,
			WorkspacePath: t.TempDir(), ProviderConversationID: old.ProviderConversationID(),
		})
		return err
	})
	return h, svc, resumed, markerCleared, unblock
}

func wakeTurnState(t *testing.T, svc *chatsvc.Service, id string, want domain.TurnState) {
	t.Helper()
	snapshot, err := svc.Snapshot(context.Background(), testSession)
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range snapshot.Turns {
		if turn.ID == id {
			if turn.State != want {
				t.Fatalf("turn %s state=%s want=%s: %+v", id, turn.State, want, turn)
			}
			return
		}
	}
	t.Fatalf("durable turn %s missing from %+v", id, snapshot.Turns)
}

func TestWakeQueuePersistsAfterMarkerClearAndStopKeepsLaterMessage(t *testing.T) {
	h, svc, resumed, cleared, unblock := wakingQueueHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	first, err := svc.RelayChatTurnWithID(ctx, testSession, "before marker clear", "wake-first")
	if err != nil || first == "" {
		t.Fatalf("first relay=%q err=%v", first, err)
	}
	select {
	case <-cleared:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	rec, found, err := h.st.GetSession(ctx, testSession)
	if err != nil || !found || rec.HibernatedAt != nil {
		t.Fatalf("marker was not cleared: %+v, %v", rec, err)
	}
	// The provider cannot start until unblock. Both ingress paths must commit
	// independently of startup, and duplicates must not create another turn.
	short, cancelShort := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancelShort()
	second, err := svc.Send(short, testSession, ports.ChatUserMessage{Text: "after marker clear", ClientMessageID: "wake-second"})
	if err != nil || second.ID == "" || second.State != domain.TurnStateQueued {
		t.Fatalf("wake send=%+v err=%v", second, err)
	}
	third, err := svc.RelayChatTurnWithID(short, testSession, "another relay during wake", "wake-third")
	if err != nil || third == "" {
		t.Fatalf("marker-clear relay=%q err=%v", third, err)
	}
	duplicate, err := svc.RelayChatTurnWithID(short, testSession, "another relay during wake", "wake-third")
	if err != nil || duplicate != "" {
		t.Fatalf("duplicate relay=%q err=%v", duplicate, err)
	}
	if _, err := svc.RelayChatTurnWithID(short, testSession, "different body", "wake-third"); !errors.Is(err, domain.ErrClientMessageConflict) {
		t.Fatalf("changed duplicate=%v", err)
	}
	wakeTurnState(t, svc, first, domain.TurnStateQueued)
	wakeTurnState(t, svc, second.ID, domain.TurnStateQueued)
	wakeTurnState(t, svc, third, domain.TurnStateQueued)
	if err := svc.CancelQueuedTurn(ctx, testSession, second.ID); err != nil {
		t.Fatal(err)
	}
	wakeTurnState(t, svc, second.ID, domain.TurnStateCancelled)
	wakeTurnState(t, svc, first, domain.TurnStateQueued)
	if err := svc.Interrupt(ctx, testSession); err != nil {
		t.Fatalf("stop while waking: %v", err)
	}
	wakeTurnState(t, svc, first, domain.TurnStateInterrupted)
	wakeTurnState(t, svc, third, domain.TurnStateInterrupted)
	later, err := svc.RelayChatTurnWithID(ctx, testSession, "after stop", "wake-later")
	if err != nil || later == "" {
		t.Fatalf("post-stop message=%q err=%v", later, err)
	}
	wakeTurnState(t, svc, later, domain.TurnStateQueued)
	if got := resumed.sentTexts(); len(got) != 0 {
		t.Fatalf("provider started before the wake was released: %v", got)
	}
	unblock()
	if err := svc.WaitForWake(ctx, testSession); err != nil {
		t.Fatal(err)
	}
	if got := resumed.sentTexts(); len(got) != 1 || got[0] != "after stop" {
		t.Fatalf("wrong provider messages after wake: %v", got)
	}
	if err := svc.DrainQueued(ctx, testSession); err != nil {
		t.Fatal(err)
	}
	if got := resumed.sentTexts(); len(got) != 1 {
		t.Fatalf("duplicate promotion: %v", got)
	}
}

func TestFailedWakeSettlesAcceptedMarkerClearMessages(t *testing.T) {
	_, svc, resumed, cleared, unblock := wakingQueueHarness(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	first, err := svc.RelayChatTurnWithID(ctx, testSession, "before failure", "wake-fail-first")
	if err != nil || first == "" {
		t.Fatalf("relay=%q err=%v", first, err)
	}
	select {
	case <-cleared:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	second, err := svc.RelayChatTurnWithID(ctx, testSession, "accepted before failure", "wake-fail-second")
	if err != nil || second == "" {
		t.Fatalf("marker-clear relay=%q err=%v", second, err)
	}
	wakeTurnState(t, svc, second, domain.TurnStateQueued)
	unblock()
	if err := svc.WaitForWake(ctx, testSession); err != nil {
		t.Fatal(err)
	}
	wakeTurnState(t, svc, first, domain.TurnStateFailed)
	wakeTurnState(t, svc, second, domain.TurnStateFailed)
	snapshot, err := svc.Snapshot(ctx, testSession)
	if err != nil {
		t.Fatal(err)
	}
	for _, turn := range snapshot.Turns {
		if (turn.ID == first || turn.ID == second) && turn.ErrorMessage == "" {
			t.Fatalf("wake failure did not retain a reason: %+v", turn)
		}
	}
	if _, err := svc.RelayChatTurnWithID(ctx, testSession, "not a new wake", "wake-later"); err == nil {
		t.Fatal("generic Ready row admitted an agentless message after the failed wake")
	}
	if got := resumed.sentTexts(); len(got) != 0 {
		t.Fatalf("provider sent after failure: %v", got)
	}
}

func TestExplicitTeardownFencesLateWakeRegistration(t *testing.T) {
	_, svc, resumed, cleared, unblock := wakingQueueHarness(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	first, err := svc.RelayChatTurnWithID(ctx, testSession, "before teardown", "wake-teardown")
	if err != nil || first == "" {
		t.Fatalf("relay=%q err=%v", first, err)
	}
	select {
	case <-cleared:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	if err := svc.Stop(ctx, testSession); err != nil {
		t.Fatal(err)
	}
	unblock()
	if err := svc.WaitForWake(ctx, testSession); err != nil {
		t.Fatal(err)
	}
	wakeTurnState(t, svc, first, domain.TurnStateInterrupted)
	if svc.HasLiveChatController(testSession) || len(resumed.sentTexts()) != 0 {
		t.Fatal("explicit teardown reopened a native controller")
	}
}

// A normal switch recovery stops the current controller and immediately
// starts another one. It need not wait for an obsolete wake callback to
// return. The old wake must neither block that start nor drain its replacement.
func TestRegisteredWakeAllowsOrdinaryStopThenReplacement(t *testing.T) {
	h, old := settledHibernationHarness(t, domain.TurnStateCompleted)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	if slept, err := h.svc.HibernateChat(ctx, testSession); err != nil || !slept {
		t.Fatalf("hibernate = %v, %v", slept, err)
	}
	firstProvider, replacementProvider := newFakeConversation(), newFakeConversation()
	firstProvider.turnSeq, replacementProvider.turnSeq = 1, 1
	var nextID atomic.Int32
	svc := chatsvc.New(chatsvc.Options{
		Store: h.st, Reader: fullSnapshotReader(h.st), Sessions: h.st,
		Drivers:  fakeRegistry{driver: &sequenceDriver{conversations: []ports.ChatConversation{firstProvider, replacementProvider}}},
		Activity: h.activity, Log: slog.New(slog.DiscardHandler), Now: h.now,
		NewID: func() string { return fmt.Sprintf("registered-wake-%d", nextID.Add(1)) },
	})
	registered, returnWake := make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(returnWake) }) }
	t.Cleanup(func() {
		finish()
		wait, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = svc.WaitForWake(wait, testSession)
		_ = svc.Stop(wait, testSession)
	})
	svc.SetWakeCallback(func(wakeCtx context.Context, id domain.SessionID) error {
		rec, found, err := h.st.GetSession(wakeCtx, id)
		if err != nil || !found {
			return fmt.Errorf("read sleeping session: found=%v err=%w", found, err)
		}
		cleared, err := h.st.SetSessionHibernated(wakeCtx, id, rec.Revision, nil)
		if err != nil || !cleared {
			return fmt.Errorf("clear hibernation: applied=%v err=%w", cleared, err)
		}
		if _, err := svc.Start(wakeCtx, chatsvc.StartConfig{
			SessionID: id, ProjectID: testProject, Harness: domain.HarnessCodex,
			WorkspacePath: t.TempDir(), ProviderConversationID: old.ProviderConversationID(),
		}); err != nil {
			return err
		}
		close(registered)
		// A late manager/callback return is deliberate, even after Stop cancels
		// this request. The actual wake run is still in the registry.
		<-returnWake
		return nil
	})
	turn, err := svc.RelayChatTurnWithID(ctx, testSession, "accepted before switch recovery", "old-wake-message")
	if err != nil || turn == "" {
		t.Fatalf("relay=%q err=%v", turn, err)
	}
	select {
	case <-registered:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	first, err := svc.Controller(testSession)
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Stop(ctx, testSession); err != nil {
		t.Fatalf("stop registered prior wake: %v", err)
	}
	rec, found, err := h.st.GetSession(ctx, testSession)
	if err != nil || !found {
		t.Fatalf("read replacement owner: found=%v err=%v", found, err)
	}
	next, err := svc.Start(ctx, chatsvc.StartConfig{
		SessionID: testSession, ProjectID: testProject, Harness: domain.HarnessCodex,
		WorkspacePath: t.TempDir(), ProviderConversationID: old.ProviderConversationID(),
		ExpectedControllerOwner: rec.ControllerOwner(),
	})
	if err != nil || next == nil || next == first {
		t.Fatalf("ordinary replacement blocked by old wake: %v %v", next, err)
	}
	finish()
	if err := svc.WaitForWake(ctx, testSession); err != nil {
		t.Fatal(err)
	}
	if current, err := svc.Controller(testSession); err != nil || current != next {
		t.Fatalf("late wake replaced the actual current controller: %v %v", current, err)
	}
	wakeTurnState(t, svc, turn, domain.TurnStateFailed)
	if len(firstProvider.sentTexts()) != 0 || len(replacementProvider.sentTexts()) != 0 {
		t.Fatal("old queued turn was sent to a retired or replacement provider")
	}
	if _, err := svc.Send(ctx, testSession, ports.ChatUserMessage{Text: "new owner message", ClientMessageID: "replacement-message"}); err != nil {
		t.Fatal(err)
	}
	if got := replacementProvider.sentTexts(); len(got) != 1 || got[0] != "new owner message" {
		t.Fatalf("replacement owner delivery = %v", got)
	}
}
