package sessionmanager

import (
	"context"
	"errors"
	"os"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const manualClaudeOperation = "manual Claude Code"

// OpenManualClaude accepts the generation seen in the verified snapshot.
// Reconnects may only attach. A new process requires an explicit start against
// a known exited generation, while holding the ordinary resume barrier.
func (m *Manager) OpenManualClaude(ctx context.Context, id domain.SessionID, generation string, start bool) (ports.FencedRuntimeRef, error) {
	var zero ports.FencedRuntimeRef
	if err := m.beginAgentResume(ctx, id); err != nil {
		return zero, relaunchFailed("worker admission", err)
	}
	defer m.endAgentResume(id)
	rec, err := m.getRecord(ctx, id)
	if err != nil {
		return zero, relaunchFailed("worker lookup", err)
	}
	if id == "" || rec.ID != id || rec.ProjectID == "" || rec.Kind != domain.KindWorker || rec.ReviewOnly ||
		rec.IsTerminated || rec.IsTaskPreparation || rec.Harness != domain.HarnessClaudeCode ||
		rec.Mode != domain.SessionModeTUI || rec.ProvisionState.WithDefault() != domain.SessionProvisionReady ||
		generation == "" || generation != rec.Metadata.RuntimeLaunchID || rec.Metadata.RuntimeHandleID == "" {
		return zero, ErrNotResumable
	}
	if active, err := m.hasActiveInterfaceTransition(ctx, id); err != nil || active {
		return zero, relaunchFailed("interface check", errors.Join(err, ErrInterfaceTransitionInProgress))
	}
	ref := ports.FencedRuntimeRef{SessionID: id, Handle: runtimeHandle(rec.Metadata), Generation: generation}
	probe := m.runtime.ProbeFencedRuntime(ctx, ref)
	if !start {
		if !rec.IsManualClaude() || probe.Liveness != ports.FencedAlive || rec.Activity.State == domain.ActivityExited {
			return zero, ErrAgentExited
		}
		return ref, nil
	}
	if rec.Activity.State != domain.ActivityExited || probe.Liveness != ports.FencedDead {
		return zero, ErrAgentNotExited
	}
	// Refuse a missing workspace instead of restoring a checkout on an SSH open.
	if info, err := os.Stat(rec.Metadata.WorkspacePath); err != nil || !info.IsDir() {
		return zero, ErrInterfaceWorkspaceUnavailable
	}
	release, err := m.beginHarnessUse(rec.Harness)
	if err != nil {
		return zero, relaunchFailed("harness check", err)
	}
	defer release()
	project, err := m.loadProject(ctx, rec.ProjectID)
	if err != nil {
		return zero, relaunchFailed("project lookup", err)
	}
	if project.ID != string(rec.ProjectID) {
		return zero, ErrNotResumable
	}
	ref.Generation = domain.ManualClaudeLaunchPrefix + m.newLaunchID()
	result, err := m.relaunchSessionWithPolicyAndGeneration(ctx, manualClaudeOperation, rec, project, workspaceInfo(rec),
		&ref.Handle, true, false, ref.Generation, domain.SessionInterfaceTransitionHistoryStrict)
	if err != nil {
		return zero, err
	}
	ref.Handle = runtimeHandle(result.Session.Metadata)
	if result.Session.Metadata.RuntimeLaunchID != ref.Generation || result.Session.IsTerminated ||
		m.runtime.ProbeFencedRuntime(ctx, ref).Liveness != ports.FencedAlive {
		return zero, ErrAgentExited
	}
	return ref, nil
}
