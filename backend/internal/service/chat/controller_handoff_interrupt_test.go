package chat_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/store"
)

type lateHandoffInterruptConversation struct {
	*fakeConversation
	interruptErr    error
	interruptTarget string
}

func (c *lateHandoffInterruptConversation) Interrupt(_ context.Context, turn string) error {
	c.interruptTarget = turn
	return c.interruptErr
}

func TestChatHandoffInterruptAbortSendsTheNextMessageWhenTheTurnEnds(t *testing.T) {
	for _, tc := range []struct {
		name         string
		interruptErr error
	}{
		{"interrupt accepted", nil},
		{"interrupt sent then switch canceled", context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &lateHandoffInterruptConversation{fakeConversation: newFakeConversation(), interruptErr: tc.interruptErr}
			h := newHarnessWithConversation(t, provider)
			ctx := context.Background()
			send := func(text string) {
				t.Helper()
				if _, err := h.svc.Send(ctx, testSession, ports.ChatUserMessage{Text: text, ClientMessageID: text}); err != nil {
					t.Fatalf("send %q: %v", text, err)
				}
			}
			barrier := func(turn, id string) {
				t.Helper()
				provider.emit(ports.ChatEvent{
					Kind: ports.ChatEventActivityCompleted, ProviderTurnID: turn, ProviderItemID: id,
					ActivityKind: domain.ActivityKindCommand, ActivityStatus: domain.ActivityStatusCompleted, Summary: id,
				})
				h.awaitSnapshot(t, func(s store.ConversationSnapshot) bool {
					for _, a := range s.Activities {
						if a.ProviderItemID == id {
							return true
						}
					}
					return false
				})
			}
			send("first")
			provider.emit(ports.ChatEvent{Kind: ports.ChatEventTurnStarted, ProviderTurnID: "provider-turn-1"})
			barrier("provider-turn-1", "first-started")
			if err := h.svc.PrepareChatHandoff(ctx, testSession, domain.SessionInterfaceTransitionInterrupt); !errors.Is(err, tc.interruptErr) {
				t.Fatalf("prepare handoff = %v, want %v", err, tc.interruptErr)
			}
			if got := provider.interruptTarget; got != "provider-turn-1" {
				t.Fatalf("interrupt target = %q", got)
			}
			h.svc.AbortChatHandoff(testSession)
			send("second")

			provider.emit(
				ports.ChatEvent{Kind: ports.ChatEventTurnStarted, ProviderTurnID: "unrelated-turn", ProviderConversationID: "other-thread"},
				ports.ChatEvent{Kind: ports.ChatEventTurnCompleted, ProviderTurnID: "unrelated-turn", ProviderConversationID: "other-thread", TurnState: domain.TurnStateInterrupted},
			)
			barrier("provider-turn-1", "unrelated-finished")
			if got := provider.sentTexts(); !slices.Equal(got, []string{"first"}) {
				t.Fatalf("unrelated interruption dispatched messages: %v", got)
			}
			interrupted := ports.ChatEvent{
				Kind: ports.ChatEventTurnCompleted, ProviderTurnID: "provider-turn-1",
				TurnState: domain.TurnStateInterrupted,
			}
			provider.emit(interrupted)
			barrier("provider-turn-1", "handoff-interrupt-finished")
			if got := provider.sentTexts(); !slices.Equal(got, []string{"first", "second"}) {
				t.Fatalf("exact interrupted turn did not dispatch the next message once: %v", got)
			}

			send("third")
			provider.emit(interrupted)
			barrier("provider-turn-2", "duplicate-finished")
			if got := provider.sentTexts(); !slices.Equal(got, []string{"first", "second"}) {
				t.Fatalf("duplicate completion dispatched queued work: %v", got)
			}
		})
	}
}
