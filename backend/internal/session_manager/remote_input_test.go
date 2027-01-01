package sessionmanager

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type remoteInputStartedRuntime struct {
	*fakeRuntime
	started bool
	err     error
}

func (r *remoteInputStartedRuntime) IsStartedChildAlive(context.Context, ports.RuntimeHandle) (bool, error) {
	return r.started, r.err
}

func TestRemoteInputRequiresStartedChildEvidence(t *testing.T) {
	_, _, rt, rec := newProviderSwitchWorker()
	handle := runtimeHandle(rec.Metadata)
	if remoteInputStarted(t.Context(), rt, handle) {
		t.Fatal("runtime without started-child evidence was accepted")
	}
	for _, tc := range []struct {
		name    string
		started bool
		err     error
		want    bool
	}{
		{"started", true, nil, true}, {"deferred PID zero", false, nil, false}, {"probe error", true, errors.New("unavailable"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := &remoteInputStartedRuntime{fakeRuntime: rt, started: tc.started, err: tc.err}
			if got := remoteInputStarted(t.Context(), fixture, handle); got != tc.want {
				t.Fatalf("started proof=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestRemoteInputResolvesOnlyExistingOrdinaryLiveGeneration(t *testing.T) {
	m, st, rt, rec := newProviderSwitchWorker()
	m.runtime = &remoteInputStartedRuntime{fakeRuntime: rt, started: true}
	rec.Harness = domain.HarnessAgy
	st.sessions[rec.ID] = rec
	ref, err := m.OpenRemoteInput(t.Context(), rec.ID, rec.Metadata.RuntimeLaunchID)
	if err != nil || ref.SessionID != rec.ID || ref.Generation != rec.Metadata.RuntimeLaunchID || ref.Handle.ID != rec.Metadata.RuntimeHandleID {
		t.Fatalf("live ordinary AGY resolution = %+v, %v", ref, err)
	}
	if rt.created != 0 || rt.destroyed != 0 {
		t.Fatal("resolve launched or stopped a worker")
	}
	for _, name := range []string{"wrong generation", "exited", "terminated", "review", "chat", "orchestrator", "manual", "probe"} {
		t.Run(name, func(t *testing.T) {
			changed := rec
			gen := rec.Metadata.RuntimeLaunchID
			rt.fencedResult = ports.FencedProbeResult{}
			switch name {
			case "wrong generation":
				gen = "stale"
			case "exited":
				changed.Activity.State = domain.ActivityExited
			case "terminated":
				changed.IsTerminated = true
			case "review":
				changed.ReviewOnly = true
			case "chat":
				changed.Mode = domain.SessionModeChat
			case "orchestrator":
				changed.Kind = domain.KindOrchestrator
			case "manual":
				gen = domain.ManualClaudeLaunchPrefix + "other"
				changed.Metadata.RuntimeLaunchID = gen
			case "probe":
				rt.fencedResult = ports.FencedProbeResult{Liveness: ports.FencedUnknown}
			}
			st.sessions[rec.ID] = changed
			if _, err := m.OpenRemoteInput(t.Context(), rec.ID, gen); err == nil {
				t.Fatal("invalid worker generation resolved")
			}
			if rt.created != 0 || rt.destroyed != 0 {
				t.Fatal("invalid resolution mutated worker")
			}
		})
	}
}
