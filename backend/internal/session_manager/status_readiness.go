package sessionmanager

import (
	"context"
	"errors"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// A slow or unavailable provider must not leave the board loading forever.
// This is a verification deadline, not an artificial delay before publication.
const statusVerificationLimit = 30 * time.Second

type statusRecovery struct {
	pending                   bool
	failed                    *domain.SessionRecord
	directRuntimeUnproven     bool
	interruptedDirectUnproven bool
}

// StatusRecoveryRevision fences API snapshots read concurrently with recovery.
func (m *Manager) StatusRecoveryRevision() uint64 {
	m.statusRecoveryMu.RLock()
	defer m.statusRecoveryMu.RUnlock()
	return m.statusRecoveryRevision
}

// SessionStatusReadiness describes this daemon's recovery observation. It is
// deliberately not durable: a new daemon must verify the sessions again.
func (m *Manager) SessionStatusReadiness(rec domain.SessionRecord) string {
	m.statusRecoveryMu.RLock()
	defer m.statusRecoveryMu.RUnlock()
	result, found := m.statusRecoveries[rec.ID]
	if found {
		// A deadline cancels the recovery context, but the dependency must return
		// before another attempt can safely own this session. Keep the UI checking
		// until the operation gate has actually been released.
		if result.pending {
			return "checking"
		}
		if result.failed != nil && !rec.IsTerminated && (rec.Activity.State != domain.ActivityExited || result.interruptedDirectUnproven) &&
			rec.ControllerOwner() == result.failed.ControllerOwner() && rec.Activity == result.failed.Activity {
			return "unavailable"
		}
		return "ready"
	}
	select {
	case <-m.startupBackgroundReconcileDone:
		if m.statusRecoveryFailed {
			return "unavailable"
		}
		return "ready"
	default:
	}
	return "checking"
}

func (m *Manager) beginStatusRecovery(id domain.SessionID) {
	m.statusRecoveryMu.Lock()
	defer m.statusRecoveryMu.Unlock()
	result := m.statusRecoveries[id]
	result.pending = true
	m.statusRecoveries[id] = result
	m.statusRecoveryRevision++
}

// markFreshSessionStatusReady keeps a session created by this daemon outside
// the startup snapshot's failure state. A concurrent startup recovery remains
// authoritative once it has already claimed the same session.
func (m *Manager) markFreshSessionStatusReady(id domain.SessionID) {
	m.statusRecoveryMu.Lock()
	defer m.statusRecoveryMu.Unlock()
	select {
	case <-m.startupBackgroundReconcileDone:
		// After a successful startup, an untracked session already reads as ready;
		// avoid turning ordinary spawns into recovery-revision changes.
		if !m.statusRecoveryFailed {
			return
		}
	default:
	}
	if result, found := m.statusRecoveries[id]; found && result.pending {
		return
	}
	m.statusRecoveries[id] = statusRecovery{}
	m.statusRecoveryRevision++
}

func (m *Manager) finishStatusRecovery(ctx context.Context, before domain.SessionRecord, recoveryErr error) {
	result := statusRecovery{}
	observed := before
	if recoveryErr != nil {
		current, found, err := m.store.GetSession(ctx, before.ID)
		if err == nil && found {
			before = current
		}
		result.failed = &before
		result.directRuntimeUnproven = errors.Is(recoveryErr, ports.ErrPersistedSessionRuntimeUnproven) && samePersistedRuntimeGeneration(observed, before)
		result.interruptedDirectUnproven = result.directRuntimeUnproven && m.interruptedRecoveryIntentMatches(before)
	}
	m.statusRecoveryMu.Lock()
	prior := m.statusRecoveries[before.ID]
	if recoveryErr != nil && !result.directRuntimeUnproven && prior.directRuntimeUnproven && prior.failed != nil && samePersistedRuntimeGeneration(*prior.failed, before) {
		// A later failed operation is not positive runtime evidence. Keep
		// the prior exact-generation retry fence until verification succeeds.
		result.directRuntimeUnproven = true
		result.interruptedDirectUnproven = prior.interruptedDirectUnproven
	}
	m.statusRecoveries[before.ID] = result
	m.statusRecoveryRevision++
	m.statusRecoveryMu.Unlock()
}

// samePersistedRuntimeGeneration fences observations by the durable row and
// runtime identity, not a mutable activity or native hook timestamp. It is
// not proof of process death or physical host identity.
func samePersistedRuntimeGeneration(a, b domain.SessionRecord) bool {
	return a.ID == b.ID && !a.CreatedAt.IsZero() && a.CreatedAt.Equal(b.CreatedAt) &&
		!a.IsTerminated && !b.IsTerminated &&
		domain.NormalizeSessionMode(a.Mode) == domain.SessionModeTUI &&
		domain.NormalizeSessionMode(b.Mode) == domain.SessionModeTUI &&
		a.Metadata.RuntimeHandleID == b.Metadata.RuntimeHandleID &&
		a.Metadata.RuntimeLaunchID == b.Metadata.RuntimeLaunchID
}

// directRuntimeEvidenceUnproven suppresses an automatic retry only for the
// exact direct generation actually observed as unknown by this daemon.
// An explicit historical markerless Resume keeps its preexisting affordance;
// absence of that marker does not establish a deliberate stop or native proof.
func (m *Manager) directRuntimeEvidenceUnproven(rec domain.SessionRecord) bool {
	m.statusRecoveryMu.RLock()
	defer m.statusRecoveryMu.RUnlock()
	result, ok := m.statusRecoveries[rec.ID]
	return ok && result.directRuntimeUnproven && result.failed != nil &&
		samePersistedRuntimeGeneration(*result.failed, rec)
}
