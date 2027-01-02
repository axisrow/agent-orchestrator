package activity

import (
	"context"
	"sort"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Keep only the observation, never the terminal text or a synthetic hook.
type terminalSample struct {
	launch     string
	handle     string
	revision   int64
	state      domain.ActivityState
	observedAt time.Time
	confirmed  bool
}

func (o *Observer) lastSample(rec domain.SessionRecord, now time.Time) terminalSample {
	if samples := o.silent.Load(); samples != nil {
		last := (*samples)[rec.ID]
		if !last.observedAt.IsZero() && last.launch == rec.Metadata.RuntimeLaunchID && last.handle == rec.Metadata.RuntimeHandleID && last.revision == rec.Revision &&
			!now.Before(last.observedAt) && now.Sub(last.observedAt) <= 2*o.tick {
			return last
		}
	}
	return terminalSample{}
}

// SilentTerminalActivity is a read-only fallback for a missing first hook.
func (o *Observer) SilentTerminalActivity(rec domain.SessionRecord) domain.Activity {
	if !o.silentEligible(rec) {
		return domain.Activity{}
	}
	sample := o.lastSample(rec, o.clock())
	if !sample.confirmed {
		return domain.Activity{}
	}
	return domain.Activity{State: sample.state}
}

// Keep the extra observation lane bounded and fair. A slow inventory cannot
// cause every tick to spend one second on every silent worker. Expired and
// failed observations are never replaced with idle.
const maxSilentSamplesPerPoll = 64

func (o *Observer) silentEligible(rec domain.SessionRecord) bool {
	return (rec.Harness == domain.HarnessCodex || rec.Harness == domain.HarnessAgy) && o.agents != nil &&
		!rec.IsTerminated && rec.Activity.State == domain.ActivityIdle && rec.FirstSignalAt.IsZero() &&
		!rec.Metadata.NativeIdentityObservedAt.After(rec.Activity.LastActivityAt) &&
		domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeTUI && rec.ProvisionState.WithDefault() == domain.SessionProvisionReady &&
		rec.Metadata.RuntimeHandleID != "" && rec.Metadata.RuntimeLaunchID != ""
}

func (o *Observer) pollSilentTerminals(ctx context.Context, sessions []domain.SessionRecord) {
	// Only the Poll writer uses the cursor; the service's readers use atomic
	// immutable samples and never wait for terminal/process inspection.
	ctx, cancel := context.WithTimeout(ctx, min(10*time.Second, o.tick/3))
	defer cancel()
	eligible := make([]domain.SessionRecord, 0)
	samples := make(map[domain.SessionID]terminalSample)
	now := o.clock()
	for _, rec := range sessions {
		if !o.silentEligible(rec) {
			continue
		}
		eligible = append(eligible, rec)
		// An unvisited observation remains usable only for its original TTL.
		if sample := o.lastSample(rec, now); !sample.observedAt.IsZero() {
			samples[rec.ID] = sample
		}
	}
	sort.Slice(eligible, func(i, j int) bool { return eligible[i].ID < eligible[j].ID })
	start := sort.Search(len(eligible), func(i int) bool { return eligible[i].ID > o.silentCursor })
	for i := 0; i < min(len(eligible), maxSilentSamplesPerPoll) && ctx.Err() == nil; i++ {
		rec := eligible[(start+i)%len(eligible)]
		o.silentCursor = rec.ID
		delete(samples, rec.ID)
		if sample, ok := o.sampleSilentTerminal(ctx, rec); ok {
			samples[rec.ID] = sample
		}
	}
	o.silent.Store(&samples)
}

// Codex resumes and AGY composers can wait for input without reporting a turn.
func (o *Observer) sampleSilentTerminal(ctx context.Context, rec domain.SessionRecord) (terminalSample, bool) {
	agent, ok := o.agents.Agent(rec.Harness)
	inspector, inspects := agent.(ports.TerminalSurfaceInspector)
	runtime, supported := o.runtime.(interface {
		ports.StyledTerminalOutputReader
		ports.FencedRuntimeProber
		ports.WorkloadCommandInspector
	})
	if !ok || !inspects || !supported {
		return terminalSample{}, false
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	ref := ports.FencedRuntimeRef{SessionID: rec.ID, Handle: ports.RuntimeHandle{ID: rec.Metadata.RuntimeHandleID}, Generation: rec.Metadata.RuntimeLaunchID}
	if runtime.ProbeFencedRuntime(ctx, ref).Liveness != ports.FencedAlive {
		return terminalSample{}, false
	}
	output, err := runtime.GetStyledOutput(ctx, ref.Handle, o.outputLines)
	if err != nil {
		return terminalSample{}, false
	}
	sample := terminalSample{launch: ref.Generation, handle: ref.Handle.ID, revision: rec.Revision, observedAt: o.clock(), confirmed: true}
	switch inspector.InspectTerminalSurface(output).Work {
	case ports.TerminalSurfaceWorkActive:
		sample.state = domain.ActivityActive
	case ports.TerminalSurfaceWorkBlocked:
		sample.state = domain.ActivityBlocked
	case ports.TerminalSurfaceWorkWaitingInput:
		sample.state = domain.ActivityWaitingInput
	case ports.TerminalSurfaceWorkIdle:
		// Adapted from upstream #7610. A single idle frame can be a redraw during a running tool.
		sample.state = domain.ActivityIdle
		sample.confirmed = o.lastSample(rec, sample.observedAt).state == domain.ActivityIdle
		if sample.confirmed {
			count, err := runtime.RunningWorkloadCommands(ctx, ref.Handle, ports.SupervisedProcessRef{SessionID: rec.ID, LaunchID: ref.Generation})
			if err != nil || count != 0 {
				return terminalSample{}, false
			}
		}
	default:
		return terminalSample{}, false
	}
	return sample, runtime.ProbeFencedRuntime(ctx, ref).Liveness == ports.FencedAlive && ctx.Err() == nil
}
