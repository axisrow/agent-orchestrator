package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ReconcileExitedWorkloads restores sessions a misread liveness observation
// parked in the exited state while their agent is still running. The exited
// gate drops every hook except an explicit prompt, so without this sweep a
// single bad workload scan (or an exit report that lost a race) sticks until
// the user types into the session or presses Resume. The probe is the same
// exact-supervisor check the Resume refusal already trusts, and it excludes a
// supervisor that is merely waiting to report a real exit, so a genuine exit
// is never revived. The daemon runs it on a short ticker; a session the probe
// cannot prove alive keeps its state.
func (m *Manager) ReconcileExitedWorkloads(ctx context.Context) error {
	recs, err := m.store.ListAllSessions(ctx)
	if err != nil {
		return fmt.Errorf("exited reconcile: list sessions: %w", err)
	}
	for _, rec := range recs {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if rec.IsTerminated || rec.IsTaskPreparation || rec.HibernatedAt != nil || rec.RuntimeReleased() ||
			rec.Activity.State != domain.ActivityExited ||
			(rec.Kind != domain.KindWorker && rec.Kind != domain.KindOrchestrator) ||
			domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeTUI ||
			rec.ProvisionState.WithDefault() != domain.SessionProvisionReady {
			continue
		}
		m.reconcileExitedWorkload(ctx, rec)
	}
	return nil
}

func (m *Manager) reconcileExitedWorkload(ctx context.Context, rec domain.SessionRecord) {
	handleID := strings.TrimSpace(rec.Metadata.RuntimeHandleID)
	launchID := strings.TrimSpace(rec.Metadata.RuntimeLaunchID)
	if handleID == "" || launchID == "" {
		return
	}
	inspector, ok := m.runtime.(ports.ExactSupervisedProcessInspector)
	if !ok {
		return
	}
	probeCtx, cancel := context.WithTimeout(ctx, m.statusVerificationLimit)
	defer cancel()
	if err := m.beginAgentOperation(probeCtx, rec.ID, agentOperationResume); err != nil {
		if !errors.Is(err, errAgentOperationInProgress) {
			m.logger.Warn("exited reconcile: could not fence session", "sessionID", rec.ID, "error", err)
		}
		return
	}
	defer m.endAgentOperation(rec.ID, agentOperationResume)
	alive, err := inspector.IsExactSupervisedProcessAlive(probeCtx, ports.RuntimeHandle{ID: handleID}, ports.SupervisedProcessRef{
		SessionID: rec.ID,
		LaunchID:  launchID,
	})
	if err != nil {
		m.logger.Warn("exited reconcile: agent liveness probe failed", "sessionID", rec.ID, "launch", launchID, "error", err)
		return
	}
	if !alive {
		return
	}
	signal := ports.ActivitySignal{
		Valid:            true,
		State:            domain.ActivityIdle,
		Event:            "liveness-probe",
		LaunchID:         launchID,
		ExpectedRevision: &rec.Revision,
		Timestamp:        m.clock(),
	}
	if err := m.lcm.ApplyActivitySignal(probeCtx, rec.ID, signal); err != nil {
		m.logger.Warn("exited reconcile: activity reconcile failed", "sessionID", rec.ID, "launch", launchID, "error", err)
		return
	}
	m.logger.Info("exited reconcile: live agent restored to idle", "sessionID", rec.ID, "launch", launchID)
}
