package chat_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	chatsvc "github.com/aoagents/agent-orchestrator/backend/internal/service/chat"
	sqlite "github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

type receiptConversation struct {
	*terminatingConversation
	ack     func(string) error
	eventMu sync.Mutex
}

func (c *receiptConversation) Close() error {
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	return c.fakeConversation.Close()
}

func (c *receiptConversation) emit(events ...ports.ChatEvent) {
	c.eventMu.Lock()
	defer c.eventMu.Unlock()
	c.fakeConversation.emit(events...)
}

func (c *receiptConversation) AcknowledgeProviderEvent(_ context.Context, id string) error {
	return c.ack(id)
}

type flakyReceiptStore struct {
	chatsvc.Store
	failures atomic.Int32 // -1 fails permanently; positive counts transient failures.
}

func (s *flakyReceiptStore) ProjectProviderEvent(
	ctx context.Context, conversationID string, session domain.SessionID,
	generation, providerEventID, method, payloadJSON string, now time.Time,
	project func(context.Context) error,
) (bool, error) {
	return s.Store.ProjectProviderEvent(ctx, conversationID, session, generation,
		providerEventID, method, payloadJSON, now, func(txCtx context.Context) error {
			if err := project(txCtx); err != nil {
				return err
			}
			if method == string(ports.ChatEventMessageDelta) && s.failures.Load() != 0 {
				if s.failures.Load() > 0 {
					s.failures.Add(-1)
				}
				return errors.New("injected event transaction rollback")
			}
			return nil
		})
}

func TestPersistentProjectionNeverAcknowledgesPastFailedOutput(t *testing.T) {
	for _, failures := range []int32{1, -1} {
		name := "transient failure retries in order"
		if failures < 0 {
			name = "permanent failure detaches without acknowledging completion"
		}
		t.Run(name, func(t *testing.T) {
			acknowledged := make(chan string, 4)
			conv := &receiptConversation{
				terminatingConversation: &terminatingConversation{fakeConversation: newFakeConversation()},
				ack:                     func(id string) error { acknowledged <- id; return nil },
			}
			h := newHarnessWithConversationAndStore(t, conv, func(st *sqlite.Store) chatsvc.Store {
				flaky := &flakyReceiptStore{Store: st}
				flaky.failures.Store(failures)
				return flaky
			})
			turn, err := h.ctrl.Send(context.Background(), ports.ChatUserMessage{Text: "first"})
			if err != nil {
				t.Fatal(err)
			}
			conv.emit(
				ports.ChatEvent{Kind: ports.ChatEventTurnStarted, ProviderTurnID: turn.ProviderTurnID},
				ports.ChatEvent{Kind: ports.ChatEventMessageDelta, ProviderTurnID: turn.ProviderTurnID, ProviderItemID: "answer", ProviderEventID: "output", Delta: "retained answer"},
				ports.ChatEvent{Kind: ports.ChatEventTurnCompleted, ProviderTurnID: turn.ProviderTurnID, ProviderEventID: "completion", TurnState: domain.TurnStateCompleted},
			)
			if failures > 0 {
				for _, want := range []string{"output", "completion"} {
					select {
					case got := <-acknowledged:
						if got != want {
							t.Fatalf("ack %q, want %q", got, want)
						}
					case <-time.After(3 * time.Second):
						t.Fatalf("missing ack %s", want)
					}
				}
				snapshot := h.awaitSnapshot(t, func(s store.ConversationSnapshot) bool {
					return len(s.Turns) == 1 && s.Turns[0].State == domain.TurnStateCompleted
				})
				if len(snapshot.Messages) != 2 || snapshot.Messages[1].Text != "retained answer" {
					t.Fatalf("acknowledged without exactly-once output: %+v", snapshot.Messages)
				}
				return
			}
			done := make(chan struct{})
			go func() { h.ctrl.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("failed projection did not detach")
			}
			select {
			case id := <-acknowledged:
				t.Fatalf("acknowledged past failed output: %s", id)
			default:
			}
			if conv.terminated.Load() {
				t.Fatal("projection failure destroyed replay owner")
			}
			snapshot, err := h.st.LoadConversationSnapshot(context.Background(), h.ctrl.ConversationID())
			if err != nil || len(snapshot.Turns) != 1 || snapshot.Turns[0].State != domain.TurnStateRunning {
				t.Fatalf("failed projection falsely settled turn: %+v, %v", snapshot.Turns, err)
			}
			if err := h.svc.Stop(context.Background(), testSession); err != nil || h.hostStops.Load() != 1 {
				t.Fatalf("explicit stop after failed attachment did not destroy host: calls=%d err=%v", h.hostStops.Load(), err)
			}
		})
	}
}

func TestPersistentCompletionIsAcknowledgedBeforeQueuedTurnDispatch(t *testing.T) {
	for _, ackFails := range []bool{false, true} {
		name := "acknowledged"
		if ackFails {
			name = "ack failure retains queue"
		}
		t.Run(name, func(t *testing.T) {
			var acknowledged, dispatchedBeforeAck atomic.Bool
			conv := &receiptConversation{
				terminatingConversation: &terminatingConversation{fakeConversation: newFakeConversation()},
				ack: func(id string) error {
					if id == "completion" {
						if ackFails {
							return errors.New("connection lost before ack")
						}
						acknowledged.Store(true)
					}
					return nil
				},
			}
			conv.onSend = func(id string) {
				if id == "provider-turn-2" && !acknowledged.Load() {
					dispatchedBeforeAck.Store(true)
				}
			}
			h := newHarnessWithConversation(t, conv)
			ctx := context.Background()
			turn, err := h.ctrl.Send(ctx, ports.ChatUserMessage{Text: "first"})
			if err != nil {
				t.Fatal(err)
			}
			conv.emit(ports.ChatEvent{Kind: ports.ChatEventTurnStarted, ProviderTurnID: turn.ProviderTurnID})
			h.awaitSnapshot(t, func(s store.ConversationSnapshot) bool {
				return len(s.Turns) == 1 && s.Turns[0].State == domain.TurnStateRunning
			})
			queued, err := h.ctrl.Send(ctx, ports.ChatUserMessage{Text: "second"})
			if err != nil || queued.State != domain.TurnStateQueued {
				t.Fatalf("queue: %+v, %v", queued, err)
			}
			conv.emit(ports.ChatEvent{Kind: ports.ChatEventTurnCompleted, ProviderTurnID: turn.ProviderTurnID, ProviderEventID: "completion", TurnState: domain.TurnStateCompleted})
			if ackFails {
				done := make(chan struct{})
				go func() { h.ctrl.Wait(); close(done) }()
				select {
				case <-done:
				case <-time.After(3 * time.Second):
					t.Fatal("ack failure did not detach")
				}
				if len(conv.sentTexts()) != 1 || conv.terminated.Load() {
					t.Fatal("ack failure dispatched queued work or destroyed provider")
				}
			} else {
				h.awaitSnapshot(t, func(s store.ConversationSnapshot) bool {
					return turnStateByText(t, s)["second"] == domain.TurnStateRunning
				})
			}
			if dispatchedBeforeAck.Load() {
				t.Fatal("queued turn dispatched before previous completion was acknowledged")
			}
		})
	}
}

func TestProviderPreservationReportRequiresLiveController(t *testing.T) {
	provider := &terminatingConversation{fakeConversation: newFakeConversation()}
	h := newHarnessWithConversation(t, provider)
	if !h.svc.PreservesProviderOnRestart(testSession) || h.svc.PreservesProviderOnRestart("missing") {
		t.Fatal("preservation report does not match established ownership")
	}
	h.svc.StopAll(context.Background())
	if h.hostStops.Load() != 0 {
		t.Fatal("daemon shutdown destroyed persistent ownership")
	}
	if h.svc.PreservesProviderOnRestart(testSession) {
		t.Fatal("missing controller advertised live ownership")
	}
	if err := h.svc.Stop(context.Background(), testSession); err != nil || h.hostStops.Load() != 1 {
		t.Fatalf("explicit stop with no registered controller: calls=%d err=%v", h.hostStops.Load(), err)
	}
	ordinary := newHarness(t)
	if ordinary.svc.PreservesProviderOnRestart(testSession) {
		t.Fatal("ordinary conversation advertised persistent ownership")
	}
}

func TestPersistentTransportFailureRetainsWorkForReconnect(t *testing.T) {
	provider := &terminatingConversation{fakeConversation: newFakeConversation()}
	h := newHarnessWithConversation(t, provider)
	ctx := context.Background()
	turn, err := h.ctrl.Send(ctx, ports.ChatUserMessage{Text: "running"})
	if err != nil {
		t.Fatal(err)
	}
	provider.emit(ports.ChatEvent{Kind: ports.ChatEventTurnStarted, ProviderTurnID: turn.ProviderTurnID})
	h.awaitSnapshot(t, func(s store.ConversationSnapshot) bool {
		return len(s.Turns) == 1 && s.Turns[0].State == domain.TurnStateRunning
	})
	if _, err := h.ctrl.Send(ctx, ports.ChatUserMessage{Text: "queued"}); err != nil {
		t.Fatal(err)
	}
	provider.emit(ports.ChatEvent{
		Kind: ports.ChatEventControllerState, ControllerState: ports.ChatControllerStopped,
		Err: ports.ErrChatRecoveryInconclusive,
	})
	_ = provider.Close()
	h.ctrl.Wait()
	snapshot, err := h.st.LoadConversationSnapshot(ctx, h.ctrl.ConversationID())
	if err != nil {
		t.Fatal(err)
	}
	states := turnStateByText(t, snapshot)
	if states["running"] != domain.TurnStateRunning || states["queued"] != domain.TurnStateQueued {
		t.Fatalf("transport failure settled surviving provider work: %v", states)
	}
	if h.ctrl.State() != ports.ChatControllerStopped || provider.terminated.Load() {
		t.Fatal("lost controller remained live or terminated its persistent provider")
	}
}

func TestAwakeReconnectCandidatesRequireObservedTransportLoss(t *testing.T) {
	for _, deliberate := range []bool{false, true} {
		t.Run(map[bool]string{false: "lost attachment", true: "explicit close"}[deliberate], func(t *testing.T) {
			provider := &terminatingConversation{fakeConversation: newFakeConversation()}
			h := newHarnessWithConversation(t, provider)
			if got := h.svc.InterruptedAwakeAgents(); len(got) != 0 {
				t.Fatal("live controller offered as interrupted")
			}
			if deliberate {
				if err := h.ctrl.Close(context.Background()); err != nil {
					t.Fatal(err)
				}
			} else {
				provider.emit(ports.ChatEvent{Kind: ports.ChatEventControllerState, ControllerState: ports.ChatControllerStopped, Err: ports.ErrChatRecoveryInconclusive})
				_ = provider.Close()
				h.ctrl.Wait()
			}
			deadline := time.Now().Add(time.Second)
			for time.Now().Before(deadline) {
				got := h.svc.InterruptedAwakeAgents()
				if !deliberate && len(got) == 1 {
					if got[0].SessionID != testSession || got[0].Owner.ControllerGeneration != h.ctrl.Generation() || got[0].Owner.ProviderConversationID != h.ctrl.ProviderConversationID() {
						t.Fatalf("candidate lost provider identity: %+v", got)
					}
					return
				}
				if deliberate && len(got) > 0 {
					t.Fatal("explicit close offered for automatic reconnect")
				}
				time.Sleep(time.Millisecond)
			}
			if !deliberate {
				t.Fatal("observed loss did not retain a recovery candidate")
			}
		})
	}
}

func TestAwakeReconnectProofIsInvalidatedByExplicitStop(t *testing.T) {
	provider := &terminatingConversation{fakeConversation: newFakeConversation()}
	h := newHarnessWithConversation(t, provider)
	provider.emit(ports.ChatEvent{Kind: ports.ChatEventControllerState, ControllerState: ports.ChatControllerStopped, Err: ports.ErrChatRecoveryInconclusive})
	_ = provider.Close()
	h.ctrl.Wait()
	var target domain.AwakeAgentTarget
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if list := h.svc.InterruptedAwakeAgents(); len(list) == 1 {
			target = list[0]
			break
		}
		time.Sleep(time.Millisecond)
	}
	if target.SessionID == "" {
		t.Fatal("missing interrupted proof")
	}
	if err := h.svc.Stop(context.Background(), testSession); err != nil {
		t.Fatal(err)
	}
	if len(h.svc.InterruptedAwakeAgents()) != 0 {
		t.Fatal("explicit stop retained recovery proof")
	}
	_, err := h.svc.Start(context.Background(), chatsvc.StartConfig{SessionID: testSession, Harness: domain.HarnessCodex, ReconnectOnly: true, AwakeReconnectTarget: &target, ExpectedControllerOwner: target.Owner, ProviderConversationID: target.Owner.ProviderConversationID})
	if !errors.Is(err, ports.ErrChatRecoveryInconclusive) {
		t.Fatalf("stale proof reached provider startup: %v", err)
	}
}

type closeCompletionConversation struct {
	*fakeConversation
	completedTurn string
	closeErr      error
	barrier       chan struct{}
}

func (c *closeCompletionConversation) PreservesProviderOnClose() bool { return true }

func (c *closeCompletionConversation) AcknowledgeProviderEvent(_ context.Context, id string) error {
	if id == "after-close-completion" {
		close(c.barrier)
	}
	return nil
}

func (c *closeCompletionConversation) Close() error {
	// Model ACP's irreversible local bridge close before its process operation
	// returns. The already-read completion still reaches the controller.
	c.mu.Lock()
	c.sendErr = errors.New("bridge already closed")
	c.mu.Unlock()
	c.emit(
		ports.ChatEvent{Kind: ports.ChatEventTurnCompleted, ProviderTurnID: c.completedTurn, ProviderEventID: "closing-completion", TurnState: domain.TurnStateCompleted},
		ports.ChatEvent{Kind: ports.ChatEventControllerState, ControllerState: ports.ChatControllerReady, ProviderEventID: "after-close-completion"},
	)
	if c.closeErr != nil {
		return c.closeErr
	}
	return c.fakeConversation.Close()
}

func (c *closeCompletionConversation) Terminate() error { return c.Close() }

func TestPersistentCompletionDuringCloseDoesNotDispatchWaitingTurn(t *testing.T) {
	for _, test := range []struct {
		name      string
		terminate bool
		fails     bool
	}{
		{name: "detach preserves accepted queue"},
		{name: "failed detach cannot reopen closed bridge", fails: true},
		{name: "failed termination cannot reopen closed bridge", terminate: true, fails: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			conv := &closeCompletionConversation{fakeConversation: newFakeConversation(), barrier: make(chan struct{})}
			if test.fails {
				conv.closeErr = errors.New("unconfirmed stop")
			}
			h := newHarnessWithConversation(t, conv)
			// A refused close leaves the event stream live; retire it only after
			// assertions so the existing teardown cleanup can finish.
			defer conv.fakeConversation.Close()
			first, err := h.ctrl.Send(ctx, ports.ChatUserMessage{Text: "first"})
			if err != nil {
				t.Fatal(err)
			}
			conv.completedTurn = first.ProviderTurnID
			conv.emit(ports.ChatEvent{Kind: ports.ChatEventTurnStarted, ProviderTurnID: first.ProviderTurnID})
			h.awaitSnapshot(t, func(s store.ConversationSnapshot) bool {
				return len(s.Turns) == 1 && s.Turns[0].State == domain.TurnStateRunning
			})
			queued, err := h.ctrl.Send(ctx, ports.ChatUserMessage{Text: "second"})
			if err != nil || queued.State != domain.TurnStateQueued {
				t.Fatalf("queue: %+v, %v", queued, err)
			}
			closeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			if test.fails {
				// Make the close wait return without interpreting the error as
				// evidence that the underlying provider has gone.
				cancel()
			}
			defer cancel()
			if test.terminate {
				err = h.ctrl.Terminate(closeCtx)
			} else {
				err = h.ctrl.Close(closeCtx)
			}
			if test.fails {
				if !errors.Is(err, conv.closeErr) {
					t.Fatalf("close result = %v, want %v", err, conv.closeErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			// This second event is acknowledged only after the completion's
			// projection and afterProject drain have both returned.
			select {
			case <-conv.barrier:
			case <-time.After(3 * time.Second):
				t.Fatal("completion did not finish projection")
			}
			// A delayed Ready/completion event must not reopen explicit intake.
			// Reject a new human draft (including idle-only sends) rather than
			// appending a third row and failing it on the already-closed bridge.
			for _, requireIdle := range []bool{false, true} {
				result, sendErr := h.ctrl.Send(ctx, ports.ChatUserMessage{
					Text: "third", ClientMessageID: "third-draft", RequireIdle: requireIdle,
				})
				if !errors.Is(sendErr, chatsvc.ErrNoController) || result.ID != "" {
					t.Fatalf("closed Send idle=%v: %+v, %v", requireIdle, result, sendErr)
				}
			}
			snapshot, err := h.st.LoadConversationSnapshot(ctx, h.ctrl.ConversationID())
			if err != nil {
				t.Fatal(err)
			}
			states := turnStateByText(t, snapshot)
			if len(snapshot.Turns) != 2 || states["first"] != domain.TurnStateCompleted || states["second"] != domain.TurnStateQueued {
				t.Fatalf("completion/queue state = %+v, want completed/queued", states)
			}
			conv.mu.Lock()
			calls := conv.sendCalls
			conv.mu.Unlock()
			if calls != 1 {
				t.Fatalf("provider saw %d send attempts, want only original", calls)
			}
		})
	}
}

func TestRetryTurnAfterFailedCloseRefusesNewAttemptButKeepsReplay(t *testing.T) {
	for _, replay := range []bool{false, true} {
		name := "new attempt refused"
		if replay {
			name = "existing attempt replayed"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			conv := &stuckConversation{fakeConversation: newFakeConversation(), closeErr: errors.New("unconfirmed stop")}
			h := newHarnessWithConversation(t, conv)
			defer conv.fakeConversation.Close()
			source, err := h.ctrl.Send(ctx, ports.ChatUserMessage{Text: "retry source", Origin: domain.MessageOriginHuman})
			if err != nil {
				t.Fatal(err)
			}
			conv.emit(ports.ChatEvent{
				Kind: ports.ChatEventTurnCompleted, ProviderTurnID: source.ProviderTurnID,
				TurnState: domain.TurnStateFailed, Err: errors.New("original failure"),
			})
			failedTurnSnapshot(t, h, source.ID)
			var existing domain.ConversationTurn
			wantTotal := 1
			if replay {
				existing, err = h.ctrl.RetryTurn(ctx, source.ID)
				if err != nil {
					t.Fatal(err)
				}
				conv.emit(ports.ChatEvent{
					Kind: ports.ChatEventTurnCompleted, ProviderTurnID: existing.ProviderTurnID,
					TurnState: domain.TurnStateCompleted,
				})
				h.awaitSnapshot(t, func(s store.ConversationSnapshot) bool {
					turn, found := turnByID(s, existing.ID)
					return found && turn.State == domain.TurnStateCompleted
				})
				wantTotal++
			}
			conv.mu.Lock()
			conv.sendErr = errors.New("bridge already closed")
			conv.mu.Unlock()
			closeCtx, cancel := context.WithCancel(ctx)
			cancel()
			if err := h.ctrl.Close(closeCtx); !errors.Is(err, conv.closeErr) {
				t.Fatalf("Close: %v, want %v", err, conv.closeErr)
			}
			got, err := h.ctrl.RetryTurn(ctx, source.ID)
			if replay {
				if err != nil || got.ID != existing.ID || got.State != domain.TurnStateCompleted {
					t.Fatalf("read-only replay: %+v, %v, want completed %s", got, err, existing.ID)
				}
			} else if !errors.Is(err, chatsvc.ErrNoController) || got.ID != "" {
				t.Fatalf("new closed retry: %+v, %v", got, err)
			}
			snapshot, err := h.st.LoadConversationSnapshot(ctx, h.ctrl.ConversationID())
			if err != nil {
				t.Fatal(err)
			}
			original, found := turnByID(snapshot, source.ID)
			conv.mu.Lock()
			calls := conv.sendCalls
			conv.mu.Unlock()
			if !found || original.State != domain.TurnStateFailed || len(snapshot.Turns) != wantTotal || calls != wantTotal {
				t.Fatalf("closed retry altered original or created work: original %+v turns %d calls %d, want %d", original, len(snapshot.Turns), calls, wantTotal)
			}
		})
	}
}
