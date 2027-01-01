package sessionmanager

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type stopKeyAgent struct {
	fakeAgent
	key string
}

func (a stopKeyAgent) InterruptKey() string { return a.key }

func TestStopTUITurnUsesHarnessKey(t *testing.T) {
	for _, key := range []string{"\x03", "\x1b", ""} {
		t.Run(key, func(t *testing.T) {
			m, st, rt, _ := newManager()
			st.sessions["s1"] = draftProbeRecord(domain.ActivityActive)
			m.agents = singleAgent{agent: stopKeyAgent{key: key}}
			err := m.StopTUITurn(context.Background(), "s1")
			if key == "" {
				if !errors.Is(err, ErrInterruptUnsupported) || len(rt.interrupts) != 0 {
					t.Fatalf("undeclared interrupt: err=%v writes=%v", err, rt.interrupts)
				}
				return
			}
			if err != nil || len(rt.inputs) != 1 || rt.inputs[0] != key {
				t.Fatalf("interrupt: err=%v keys=%q, want %q", err, rt.inputs, key)
			}
		})
	}
}

func TestStopTUITurnPreservesDraftAndAllowsRetry(t *testing.T) {
	probe, rt, _ := draftProbeManager(transitionSurfaceAgent{}, draftTerminalOutput)
	log := []string{}
	rt.log = &log
	m, st, _, _ := newManager()
	m.agents, m.runtime, m.interfaceTransition = probe.agents, rt, fastComposerProbe
	st.sessions["s1"] = draftProbeRecord(domain.ActivityActive)
	m.store = st
	if err := m.StopTUITurn(context.Background(), "s1"); !errors.Is(err, ErrComposerBusy) {
		t.Fatalf("draft refusal = %v, want ErrComposerBusy", err)
	}
	if len(rt.interrupts) != 0 {
		t.Fatalf("draft received interrupt: %v", rt.interrupts)
	}
	rt.outputForCall = func(int) string { return idleTerminalOutput }
	if err := m.StopTUITurn(context.Background(), "s1"); err != nil {
		t.Fatalf("retry after clearing draft: %v", err)
	}
	if len(rt.inputs) != 1 {
		t.Fatalf("interrupt writes = %q, want one", rt.inputs)
	}
}

// A normal provider Stop hook can settle the turn while the composer probe is
// reading the pane: the input lease fences controller changes, not observations.
func TestStopTUITurnRefusesTurnThatSettlesDuringProbe(t *testing.T) {
	ctx := context.Background()
	probe, rt, _ := draftProbeManager(transitionSurfaceAgent{}, idleTerminalOutput)
	m, st, _, _ := newManager()
	m.agents, m.runtime, m.interfaceTransition = probe.agents, rt, fastComposerProbe
	st.sessions["s1"] = draftProbeRecord(domain.ActivityActive)
	gate := &fencingInputGate{}
	m.SetTerminalInputGate(gate)
	rt.outputForCall = func(call int) string {
		if call == 2 {
			if err := m.lcm.ApplyActivitySignal(ctx, "s1", ports.ActivitySignal{Valid: true, State: domain.ActivityIdle, Event: "stop"}); err != nil {
				t.Fatal(err)
			}
			return idleTerminalOutput
		}
		return activeTerminalOutput
	}
	if err := m.StopTUITurn(ctx, "s1"); !errors.Is(err, ErrNoActiveTurn) || len(rt.inputs) != 0 {
		t.Fatalf("settled turn: err=%v keys=%q, want no active turn and no input", err, rt.inputs)
	}
	if gate.held != 1 || gate.released != 1 {
		t.Fatalf("fence held=%d released=%d, want 1/1", gate.held, gate.released)
	}
}

func TestStopTUITurnRefusesReplacementTurnDuringProbe(t *testing.T) {
	ctx := context.Background()
	probe, rt, _ := draftProbeManager(transitionSurfaceAgent{}, activeTerminalOutput)
	m, st, _, _ := newManager()
	m.agents, m.runtime, m.interfaceTransition = probe.agents, rt, fastComposerProbe
	rec := draftProbeRecord(domain.ActivityActive)
	rec.Metadata.LatestUserPrompt = "old prompt"
	rec.Metadata.LatestUserPromptAt = time.Now()
	st.sessions["s1"] = rec
	rt.outputForCall = func(int) string {
		// A prompt submitted before the fence closed becomes the next turn.
		fresh := st.sessions["s1"]
		fresh.Metadata.LatestUserPrompt = "new prompt"
		fresh.Metadata.LatestUserPromptAt = rec.Metadata.LatestUserPromptAt.Add(time.Second)
		st.sessions["s1"] = fresh
		return activeTerminalOutput
	}
	if err := m.StopTUITurn(ctx, "s1"); !errors.Is(err, ErrNoActiveTurn) || len(rt.inputs) != 0 {
		t.Fatalf("replacement turn: err=%v keys=%q, want no matching active turn and no input", err, rt.inputs)
	}
}
