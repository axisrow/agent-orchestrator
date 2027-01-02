package sessionmanager

import (
	"context"
	"runtime"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// OpenRemoteInput only resolves a currently running ordinary worker. It never
// launches or changes a session; ServeBound fences every subsequent attachment.
func (m *Manager) OpenRemoteInput(ctx context.Context, id domain.SessionID, generation string) (ports.FencedRuntimeRef, error) {
	var zero ports.FencedRuntimeRef
	if err := m.beginAgentResume(ctx, id); err != nil {
		return zero, err
	}
	defer m.endAgentResume(id)
	rec, err := m.getRecord(ctx, id)
	if err != nil {
		return zero, err
	}
	if id == "" || rec.ID != id || rec.ProjectID == "" || rec.Kind != domain.KindWorker || rec.ReviewOnly || rec.IsTerminated || rec.IsTaskPreparation || rec.Mode != domain.SessionModeTUI || rec.ProvisionState.WithDefault() != domain.SessionProvisionReady || rec.Activity.State == domain.ActivityExited || generation == "" || generation != rec.Metadata.RuntimeLaunchID || rec.Metadata.RuntimeHandleID == "" || strings.HasPrefix(generation, domain.ManualClaudeLaunchPrefix) {
		return zero, ErrNotResumable
	}
	if active, err := m.hasActiveInterfaceTransition(ctx, id); err != nil || active {
		return zero, ErrInterfaceTransitionInProgress
	}
	ref := ports.FencedRuntimeRef{SessionID: id, Handle: runtimeHandle(rec.Metadata), Generation: generation}
	// Windows always uses native ConPTY. A deferred PTY host can report
	// Alive while its child PID is zero; attaching it would start a process.
	// Require the existing started-child proof before permitting input.
	if runtime.GOOS == "windows" && !remoteInputStarted(ctx, m.runtime, ref.Handle) {
		return zero, ErrAgentExited
	}
	if m.runtime.ProbeFencedRuntime(ctx, ref).Liveness != ports.FencedAlive {
		return zero, ErrAgentExited
	}
	return ref, nil
}

func remoteInputStarted(ctx context.Context, rt runtimeController, handle ports.RuntimeHandle) bool {
	inspector, ok := rt.(ports.RuntimeStartedChildInspector)
	if !ok {
		return false
	}
	started, err := inspector.IsStartedChildAlive(ctx, handle)
	return started && err == nil
}
