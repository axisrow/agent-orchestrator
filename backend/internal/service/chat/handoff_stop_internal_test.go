package chat

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type handoffStopProbe struct {
	ports.ChatConversation
	err error
}

func (p handoffStopProbe) Interrupt(context.Context, string) error { return p.err }

func TestHandoffStopMarkerRequiresAcknowledgedTurn(t *testing.T) {
	c := &Controller{handoff: controllerHandoffInterfaceInterrupt, pendingTurnID: "one"}
	if c.markHandoffStoppingTurn(context.Background(), "one") || c.handoffStoppingTurn != "" {
		t.Fatal("an unacknowledged turn was marked")
	}
	c.ackedTurnID = "one"
	if c.markHandoffStoppingTurn(context.Background(), "other") || c.handoffStoppingTurn != "" {
		t.Fatal("a different turn was marked")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c.markHandoffStoppingTurn(ctx, "one") || c.handoffStoppingTurn != "" {
		t.Fatal("an interrupt already canceled before the request was marked")
	}
	if !c.markHandoffStoppingTurn(context.Background(), "one") {
		t.Fatal("the acknowledged turn was not marked")
	}
	c.handoff = controllerHandoffNone
	if c.takeHandoffStoppingTurn("other") || !c.takeHandoffStoppingTurn("one") || c.takeHandoffStoppingTurn("one") {
		t.Fatal("the marker must be consumed once by the exact turn")
	}
}

func TestHandoffStopMarkerClearedForDefinitiveRejection(t *testing.T) {
	for _, rejection := range []error{ports.ErrChatNoActiveTurn, errors.New("provider refused")} {
		c := &Controller{
			conv:          handoffStopProbe{err: rejection},
			handoff:       controllerHandoffInterfaceInterrupt,
			pendingTurnID: "one", ackedTurnID: "one",
		}
		_ = c.interruptForHandoff(context.Background())
		if c.handoffStoppingTurn != "" {
			t.Fatalf("rejection %v left a dispatch marker", rejection)
		}
	}
}
