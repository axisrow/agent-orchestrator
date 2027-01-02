package sessionmanager

import (
	"context"
	"fmt"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/runtimeselect"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const nativeContextResumeOperation = "resume native context"

func nativeContextOnlyOperation(operation string) bool {
	// Existing startup crash recovery has its own outage/retry contract.
	return operation == nativeContextResumeOperation
}

// ResumeAgentNativeContext is the explicit native-only TUI resumption path.
// Unlike ordinary Resume, missing or unverified history never becomes a new
// agent or a replay of the saved task. No public remote route is implied.
func (m *Manager) ResumeAgentNativeContext(ctx context.Context, id domain.SessionID) (RestoreResult, error) {
	return m.resumeAgentWithOperation(ctx, id, true, nativeContextResumeOperation, true)
}

// checkNativeContextSource runs under the existing session-operation guard,
// before the explicitly selected native-context recovery replaces anything.
func (m *Manager) checkNativeContextSource(ctx context.Context, _ string, rec domain.SessionRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rec.CreatedAt.IsZero() || rec.IsTerminated || rec.IsTaskPreparation || rec.HibernatedAt != nil || rec.IsManualClaude() ||
		(rec.Kind != domain.KindWorker && rec.Kind != domain.KindOrchestrator) || launchRetryArchiveRequested(rec) || rec.ProvisionState.WithDefault() != domain.SessionProvisionReady ||
		domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeTUI || rec.Activity.State != domain.ActivityExited || !rec.RuntimeReleased() ||
		m.SessionStatusReadiness(rec) != "ready" {
		return fmt.Errorf("native context source is not confirmed resumable: %w", ErrNotResumable)
	}
	// A user-selected native-context action is distinct from an outstanding
	// automatic retry. Never clear another timer's pending claim (#848).
	// The released launch is ineligible for ordinary automatic relaunch.
	m.launchRetryMu.Lock()
	pending := m.launchRetryPending[rec.ID] != nil
	m.launchRetryMu.Unlock()
	if pending || launchReservationOpen(rec.ProvisionAttempts) || m.interruptedRecovery(rec) {
		return fmt.Errorf("native context recovery already owns this session: %w", ErrNotResumable)
	}
	if _, ok := m.runtime.(ports.NativeContextExclusiveCreator); !ok {
		return fmt.Errorf("exclusive native context creation is unsupported: %w", ErrNotResumable)
	}
	meta := rec.Metadata
	if strings.TrimSpace(meta.AgentSessionID) == "" || meta.AgentSessionID != strings.TrimSpace(meta.AgentSessionID) || strings.TrimSpace(meta.RuntimeHandleID) == "" ||
		strings.TrimSpace(meta.RuntimeLaunchID) == "" || meta.AgentSessionIDLaunchID != meta.RuntimeLaunchID {
		return fmt.Errorf("native conversation identity is not bound to the stopped launch: %w", ErrNotResumable)
	}
	// A missing direct PTY registry row currently reports exact_absent even
	// without proof the detached PTY host died. Until #542's registry proof is
	// repaired, this stricter feature cannot authorize a replacement there.
	if runtimeselect.IsDirectHandle(meta.RuntimeHandleID) {
		return fmt.Errorf("native PTY host absence is not yet provable for context-only resume: %w", ErrNotResumable)
	}
	probe := m.runtime.ProbeFencedRuntime(ctx, ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: meta.RuntimeHandleID}, SessionID: rec.ID, Generation: meta.RuntimeLaunchID, NativeIdentity: meta.AgentSessionID})
	if probe.Liveness != ports.FencedDead || probe.Reason != ports.FencedReasonExactAbsent {
		return fmt.Errorf("native context source runtime absence is not proven: %w", ErrNotResumable)
	}
	return nil
}

// verifyNativeContextHistory requires positive local provider evidence. An
// unsupported probe, an error, a missing transcript, or a stale binding is
// not permission to try a fresh launch. Do not expose probe details.
func verifyNativeContextHistory(ctx context.Context, agent ports.Agent, ref ports.SessionRef, env map[string]string) error {
	id := ref.Metadata[ports.MetadataKeyAgentSessionID]
	probe, ok := agent.(ports.AgentInterfaceHandoffHistoryProbe)
	if !ok || strings.TrimSpace(id) == "" {
		return fmt.Errorf("native history evidence unavailable: %w", ErrNotResumable)
	}
	exists, err := probe.NativeConversationExists(ctx, ref, id, env)
	if err != nil || !exists {
		return fmt.Errorf("native history evidence unavailable: %w", ErrNotResumable)
	}
	return nil
}

// nativeContextRestoreArgv never invokes freshLaunchArgv. Resolvers that can
// discover another native id must return the exact persisted identity instead.
func nativeContextRestoreArgv(ctx context.Context, agent ports.Agent, cfg ports.RestoreConfig) ([]string, error) {
	id := cfg.Session.Metadata[ports.MetadataKeyAgentSessionID]
	if strings.TrimSpace(id) == "" || cfg.Prompt != "" {
		return nil, ErrNotResumable
	}
	var argv []string
	var found bool
	var err error
	if resolver, ok := agent.(ports.AgentNativeRestoreCommand); ok {
		var chosen string
		argv, chosen, found, err = resolver.GetRestoreCommandWithSessionID(ctx, cfg)
		if chosen != id {
			return nil, ErrNotResumable
		}
	} else {
		argv, found, err = agent.GetRestoreCommand(ctx, cfg)
	}
	if err != nil || !found || len(argv) == 0 {
		return nil, ErrNotResumable
	}
	return argv, nil
}
