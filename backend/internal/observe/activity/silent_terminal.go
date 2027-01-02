package activity

import (
	"context"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Keep only the observation, never the terminal text or a synthetic hook.
type terminalSample struct {
	launch    string
	revision  int64
	activity  domain.Activity
	confirmed bool
}

func (o *Observer) lastSample(rec domain.SessionRecord, now time.Time) terminalSample {
	if samples := o.silent.Load(); samples != nil {
		last := (*samples)[rec.ID]
		if last.launch == rec.Metadata.RuntimeLaunchID && last.revision == rec.Revision &&
			!now.Before(last.activity.LastActivityAt) && now.Sub(last.activity.LastActivityAt) <= 2*o.tick {
			return last
		}
	}
	return terminalSample{}
}

// SilentTerminalActivity is a read-only fallback for a missing first hook.
func (o *Observer) SilentTerminalActivity(rec domain.SessionRecord) domain.Activity {
	sample := o.lastSample(rec, o.clock())
	if !sample.confirmed {
		return domain.Activity{}
	}
	return sample.activity
}

// Codex resumes and AGY composers can wait for input without reporting a turn.
func (o *Observer) sampleSilentTerminal(ctx context.Context, rec domain.SessionRecord, now time.Time) (terminalSample, bool) {
	if (rec.Harness != domain.HarnessCodex && rec.Harness != domain.HarnessAgy) || o.agents == nil ||
		rec.IsTerminated || rec.Activity.State != domain.ActivityIdle || !rec.FirstSignalAt.IsZero() ||
		rec.Metadata.NativeIdentityObservedAt.After(rec.Activity.LastActivityAt) ||
		domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeTUI || rec.ProvisionState.WithDefault() != domain.SessionProvisionReady ||
		rec.Metadata.RuntimeHandleID == "" || rec.Metadata.RuntimeLaunchID == "" {
		return terminalSample{}, false
	}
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
	sample := terminalSample{launch: ref.Generation, revision: rec.Revision, confirmed: true}
	sample.activity.LastActivityAt = now
	switch inspector.InspectTerminalSurface(output).Work {
	case ports.TerminalSurfaceWorkActive:
		sample.activity.State = domain.ActivityActive
	case ports.TerminalSurfaceWorkBlocked:
		sample.activity.State = domain.ActivityBlocked
	case ports.TerminalSurfaceWorkWaitingInput:
		sample.activity.State = domain.ActivityWaitingInput
	case ports.TerminalSurfaceWorkIdle:
		// Adapted from upstream #7610. A single idle frame can be a redraw during a running tool.
		sample.activity.State = domain.ActivityIdle
		sample.confirmed = o.lastSample(rec, now).activity.State == domain.ActivityIdle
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
