package activity

import (
	"context"
	"errors"
	"fmt"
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
			source.err = errors.New("inventory unavailable")
			now = now.Add(DefaultTickInterval)
			if err := o.Poll(t.Context()); !errors.Is(err, source.err) {
				t.Fatal(err)
			}
			source.err = nil
			poll("") // a failed intermediate inventory breaks consecutive evidence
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
			source.err = errors.New("inventory unavailable")
			if err := o.Poll(t.Context()); !errors.Is(err, source.err) || o.SilentTerminalActivity(source.rows[0]).State != "" {
				t.Fatal("failed inventory retained evidence")
			}
			source.err = nil
			poll("")
			poll(domain.ActivityIdle)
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

type silentFairRuntime struct {
	silentRuntime
	captured []string
	advance  func()
}

func (r *silentFairRuntime) ProbeFencedRuntime(_ context.Context, ref ports.FencedRuntimeRef) ports.FencedProbeResult {
	if ref.Generation == r.launch && string(ref.SessionID) == ref.Handle.ID {
		return ports.FencedProbeResult{Liveness: ports.FencedAlive}
	}
	return ports.FencedProbeResult{Liveness: ports.FencedUnknown}
}
func (r *silentFairRuntime) GetStyledOutput(_ context.Context, handle ports.RuntimeHandle, _ int) (string, error) {
	r.captured = append(r.captured, handle.ID)
	r.advance()
	return r.screen, nil
}
func TestSilentTerminalPollBoundAndCaptureTime(t *testing.T) {
	now := time.Now().UTC()
	rows := make([]domain.SessionRecord, maxSilentSamplesPerPoll+1)
	for i := range rows {
		rec := activeSession(now, domain.HarnessCodex)
		rec.ID = domain.SessionID(fmt.Sprintf("ao-%03d", i))
		rec.Metadata.RuntimeHandleID = string(rec.ID)
		rec.Activity.State = domain.ActivityIdle
		rows[i] = rec
	}
	rt := &silentFairRuntime{silentRuntime: silentRuntime{launch: rows[0].Metadata.RuntimeLaunchID}, advance: func() { now = now.Add(time.Millisecond) }}
	rt.screen = "› Write tests for @filename\n\ngpt-5.6-sol low · ~/project\n"
	o := New(&fakeSessions{rows: rows}, &fakeSink{}, rt, fakeAgents{domain.HarnessCodex: codex.New()}, Config{Clock: func() time.Time { return now }})
	start := now
	if err := o.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(rt.captured) != maxSilentSamplesPerPoll {
		t.Fatalf("unbounded sample count: %d", len(rt.captured))
	}
	last := o.lastSample(rows[maxSilentSamplesPerPoll-1], now)
	if !last.observedAt.Equal(now) || last.observedAt.Equal(start) {
		t.Fatalf("wrong capture time: %v", last.observedAt)
	}
	rt.captured = nil
	if err := o.Poll(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(rt.captured) != maxSilentSamplesPerPoll || rt.captured[0] != string(rows[maxSilentSamplesPerPoll].ID) {
		t.Fatalf("skipped worker starved: %v", rt.captured)
	}
}
