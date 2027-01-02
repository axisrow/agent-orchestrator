package activity

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/agy"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type silentRuntime struct {
	quotaViewport
	launch   string
	commands int
}

func (r *silentRuntime) ProbeFencedRuntime(_ context.Context, ref ports.FencedRuntimeRef) ports.FencedProbeResult {
	if ref.Generation == r.launch && ref.SessionID == "ao-1" && ref.Handle.ID == "ao-1" {
		return ports.FencedProbeResult{Liveness: ports.FencedAlive}
	}
	return ports.FencedProbeResult{Liveness: ports.FencedUnknown}
}

func (r *silentRuntime) RunningWorkloadCommands(_ context.Context, _ ports.RuntimeHandle, ref ports.SupervisedProcessRef) (int, error) {
	if ref.LaunchID != r.launch || r.commands < 0 {
		return 0, errors.New("unknown workload")
	}
	return r.commands, nil
}

func TestSilentTerminalEvidence(t *testing.T) {
	for harness, screen := range map[domain.AgentHarness]string{
		domain.HarnessCodex: "› Write tests for @filename\n\ngpt-5.6-sol low · ~/project\n",
		domain.HarnessAgy:   "────────────\n>\n────────────\n? for shortcuts",
	} {
		t.Run(string(harness), func(t *testing.T) {
			now := time.Now().UTC()
			rec := activeSession(now, harness)
			rec.Activity.State = domain.ActivityIdle
			source := &fakeSessions{rows: []domain.SessionRecord{rec}}
			sink := &fakeSink{}
			rt := &silentRuntime{launch: rec.Metadata.RuntimeLaunchID}
			rt.screen = screen
			o := New(source, sink, rt, fakeAgents{domain.HarnessCodex: codex.New(), domain.HarnessAgy: agy.New()}, Config{Clock: func() time.Time { return now }})
			poll := func(want domain.ActivityState) {
				t.Helper()
				now = now.Add(DefaultTickInterval)
				if err := o.Poll(t.Context()); err != nil {
					t.Fatal(err)
				}
				if got := o.SilentTerminalActivity(source.rows[0]).State; got != want || len(sink.signals) != 0 {
					t.Fatalf("got %q, want %q, writes=%d", got, want, len(sink.signals))
				}
			}
			poll("")
			poll(domain.ActivityIdle)
			next := rec
			next.Metadata.RuntimeLaunchID = "another-launch"
			if o.SilentTerminalActivity(next).State != "" {
				t.Fatal("previous launch supplied current activity")
			}
			source.rows[0].Revision++
			if o.SilentTerminalActivity(source.rows[0]).State != "" {
				t.Fatal("stale revision")
			}
			poll("")
			rt.commands = 1
			poll("")
			rt.commands = -1
			poll("")
			poll("")
			rt.commands = 0
			poll("")
			poll(domain.ActivityIdle)
			now = now.Add(3 * DefaultTickInterval)
			if o.SilentTerminalActivity(source.rows[0]).State != "" {
				t.Fatal("expired observation")
			}
			rt.launch = "replaced"
			poll("")
			rt.launch = rec.Metadata.RuntimeLaunchID
			rt.screen = "starting up"
			poll("")
			if harness == domain.HarnessAgy {
				rt.screen = "↑/↓ Navigate"
				poll(domain.ActivityWaitingInput)
			} else {
				rt.screen = "• Working (3m • esc to interrupt)\n" + screen
				poll(domain.ActivityActive)
			}
			rt.unavailable = true
			poll("")
		})
	}
}
