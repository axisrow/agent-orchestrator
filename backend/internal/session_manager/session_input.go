package sessionmanager

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/sessionguard"
)

type agentOperationKind string

const (
	agentOperationSwitch            agentOperationKind = "switch"
	agentOperationExit              agentOperationKind = "exit"
	agentOperationResume            agentOperationKind = "resume"
	agentOperationHibernate         agentOperationKind = "hibernate"
	agentOperationKill              agentOperationKind = "kill"
	agentOperationRestore           agentOperationKind = "restore"
	agentOperationRetire            agentOperationKind = "retire"
	agentOperationReconcile         agentOperationKind = "reconcile"
	agentOperationInterfaceRecovery agentOperationKind = "interface_recovery"
)

var errAgentOperationInProgress = errors.New("session: another exclusive operation is in progress")

var _ sessionguard.InputLease = (*Manager)(nil)

// AcquireSessionInput atomically admits one pane write unless an exclusive
// operation already owns the AO session. The returned release is idempotent;
// callers hold it through the underlying pane write so a later mutation can
// close admission and wait for every already-admitted write to finish.
func (m *Manager) AcquireSessionInput(id domain.SessionID) (release func(), ok bool) {
	id = domain.SessionID(strings.TrimSpace(string(id)))
	m.agentOpMu.Lock()
	if m.agentOperationActiveLocked(id) && !m.agentSwitchDecisionInputAllowedLocked(id) {
		m.agentOpMu.Unlock()
		return nil, false
	}
	if m.inputLeases[id] == 0 {
		m.inputDrained[id] = make(chan struct{})
		if m.inputLeaseSince == nil {
			m.inputLeaseSince = make(map[domain.SessionID]time.Time)
		}
		m.inputLeaseSince[id] = time.Now()
	}
	m.inputLeases[id]++
	m.agentOpMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() { m.releaseSessionInput(id) })
	}, true
}

func (m *Manager) releaseSessionInput(id domain.SessionID) {
	m.agentOpMu.Lock()
	defer m.agentOpMu.Unlock()
	count := m.inputLeases[id]
	if count <= 1 {
		delete(m.inputLeases, id)
		delete(m.inputLeaseSince, id)
		if drained := m.inputDrained[id]; drained != nil {
			close(drained)
			delete(m.inputDrained, id)
		}
		return
	}
	m.inputLeases[id] = count - 1
}

// SessionMutationInProgress is consumed by observation-driven lifecycle paths
// that must not independently terminate a session while AO is replacing or
// relaunching its provider process. A live interface or account transition is
// one: between its source stop and the target's spawn the session's runtime is
// dead by design, and a same-mode move stays probeable all through it.
func (m *Manager) SessionMutationInProgress(id domain.SessionID) bool {
	id = domain.SessionID(strings.TrimSpace(string(id)))
	m.agentOpMu.Lock()
	active := m.agentOperationActiveLocked(id)
	m.agentOpMu.Unlock()
	if active {
		return true
	}
	m.transitionMu.Lock()
	defer m.transitionMu.Unlock()
	_, live := m.transitions[id]
	return live
}

func (m *Manager) agentOperationActiveLocked(id domain.SessionID) bool {
	_, ok := m.agentOperations[id]
	_, deferred := m.deferredInterfaceRecovery[id]
	return ok || deferred
}

func (m *Manager) agentSwitchDecisionInputAllowedLocked(id domain.SessionID) bool {
	if _, deferred := m.deferredInterfaceRecovery[id]; deferred {
		return false
	}
	switch m.agentOperations[id] {
	case agentOperationSwitch:
		_, allowed := m.switchDecisionInput[id]
		return allowed
	default:
		return false
	}
}

// beginAgentOperation closes input admission before waiting for already-issued
// leases. Because both actions share agentOpMu, a pane write is either fully
// admitted before the operation (and drained) or rejected after it; there is
// no interval in which it can pass a boolean check and write into the new
// provider generation.
func (m *Manager) beginAgentOperation(ctx context.Context, id domain.SessionID, kind agentOperationKind) error {
	return m.admitAgentOperation(ctx, id, kind, false)
}

// beginKillOperation is Kill's admission. Unlike the workspace-cleanup and
// delete paths that share agentOperationKill, it also waits, bounded, for an
// in-flight resume. That resume is usually a wake started by the user opening
// the session they are now archiving.
func (m *Manager) beginKillOperation(ctx context.Context, id domain.SessionID) error {
	return m.admitAgentOperation(ctx, id, agentOperationKill, true)
}

func (m *Manager) admitAgentOperation(ctx context.Context, id domain.SessionID, kind agentOperationKind, waitForResume bool) error {
	var drained <-chan struct{}
	var resumeDeadline time.Time
	for {
		m.agentOpMu.Lock()
		// Rechecked on every pass: a wait below can outlast the caller's
		// deadline, and a slot freed at that moment must not be claimed late.
		if err := ctx.Err(); err != nil {
			m.agentOpMu.Unlock()
			return err
		}
		if m.agentOperationActiveLocked(id) {
			current := m.agentOperations[id]
			m.agentOpMu.Unlock()
			switch {
			case current == agentOperationHibernate && kind != agentOperationHibernate:
				// Background cleanup yields to every explicit operation once its
				// bounded shutdown completes; it must not make Kill/Switch fail.
			case current == agentOperationResume && waitForResume:
				// Opening a hibernated Chat session wakes it, and the wake holds
				// a resume for as long as the provider takes to reload the
				// conversation. An archive clicked meanwhile must not fail for
				// work the user did not start: wait for the wake, bounded so a
				// wedged resume still leaves Kill most of its teardown budget.
				if resumeDeadline.IsZero() {
					resumeDeadline = time.Now().Add(m.killResumeWaitLimit())
				} else if time.Now().After(resumeDeadline) {
					m.agentWaitLogger().Warn("kill gave up waiting for a resume to finish",
						"sessionID", id, "waited", m.killResumeWaitLimit())
					return errAgentOperationInProgress
				}
			default:
				return errAgentOperationInProgress
			}
			select {
			case <-ctx.Done():
				m.agentWaitLogger().Warn("agent operation gave up waiting for another operation to finish",
					"sessionID", id, "operation", kind, "holder", current, "error", ctx.Err())
				return ctx.Err()
			case <-time.After(20 * time.Millisecond):
				continue
			}
		}
		m.agentOperations[id] = kind
		drained = m.inputDrained[id]
		m.agentOpMu.Unlock()
		break
	}
	if drained == nil {
		return nil
	}
	waitStarted := time.Now()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		// A lease that outlives the whole wait usually belongs to a write that
		// is itself waiting on this operation, such as a relay into a sleeping
		// Chat session that has to wake it first.
		m.agentOpMu.Lock()
		leases := m.inputLeases[id]
		var heldFor time.Duration
		if since, ok := m.inputLeaseSince[id]; ok {
			heldFor = time.Since(since).Round(time.Millisecond)
		}
		m.agentOpMu.Unlock()
		m.endAgentOperation(id, kind)
		m.agentWaitLogger().Warn("agent operation gave up waiting for session input to drain",
			"sessionID", id, "operation", kind, "waited", time.Since(waitStarted).Round(time.Millisecond),
			"inputLeases", leases, "oldestLeaseHeldFor", heldFor, "error", ctx.Err())
		return ctx.Err()
	}
}

// killResumeWaitBudget bounds how long Kill waits for an in-flight resume (a wake)
// before reporting the session busy. A Chat wake normally finishes in seconds;
// 30s leaves Kill 60s of its 90s teardown budget and keeps the archive request
// inside the REST layer's 60s timeout.
const killResumeWaitBudget = 30 * time.Second

func (m *Manager) killResumeWaitLimit() time.Duration {
	if m.killResumeWait > 0 {
		return m.killResumeWait
	}
	return killResumeWaitBudget
}

// Some tests build a Manager without New, so the logger may be unset.
func (m *Manager) agentWaitLogger() *slog.Logger {
	if m.logger == nil {
		return slog.Default()
	}
	return m.logger
}

// beginAgentOperations reserves every currently-unowned session before waiting
// for any admitted input to drain. Startup reconciliation uses this batch form
// so candidates queued behind its worker limit are fenced just as early as the
// candidates already being probed.
func (m *Manager) beginAgentOperations(ctx context.Context, ids []domain.SessionID, kind agentOperationKind) ([]domain.SessionID, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type reservation struct {
		id      domain.SessionID
		drained <-chan struct{}
	}
	reservations := make([]reservation, 0, len(ids))
	m.agentOpMu.Lock()
	for _, id := range ids {
		id = domain.SessionID(strings.TrimSpace(string(id)))
		if id == "" || m.agentOperationActiveLocked(id) {
			continue
		}
		m.agentOperations[id] = kind
		reservations = append(reservations, reservation{id: id, drained: m.inputDrained[id]})
	}
	m.agentOpMu.Unlock()

	for _, reservation := range reservations {
		if reservation.drained == nil {
			continue
		}
		select {
		case <-reservation.drained:
		case <-ctx.Done():
			for _, reserved := range reservations {
				m.endAgentOperation(reserved.id, kind)
			}
			return nil, ctx.Err()
		}
	}
	acquired := make([]domain.SessionID, 0, len(reservations))
	for _, reservation := range reservations {
		acquired = append(acquired, reservation.id)
	}
	return acquired, nil
}

func (m *Manager) endAgentOperation(id domain.SessionID, kind agentOperationKind) {
	m.agentOpMu.Lock()
	defer m.agentOpMu.Unlock()
	if kind == agentOperationSwitch {
		delete(m.retainedSwitches, id)
		delete(m.switchDecisionInput, id)
	}
	if current, ok := m.agentOperations[id]; ok && current == kind {
		delete(m.agentOperations, id)
		m.resumeDeferredInterfaceRecoveryLocked(id)
	}
}

// The deferred fence survives the foreign operation's release. Recovery, not
// that operation, is responsible for reopening input after its durable commit.
func (m *Manager) resumeDeferredInterfaceRecoveryLocked(id domain.SessionID) {
	transitionID, deferred := m.deferredInterfaceRecovery[id]
	if !deferred {
		return
	}
	if err := m.beginAgentSwitchAttempt(); err != nil {
		return // Preserve the fence for the next boot after shutdown admission closes.
	}
	go func() {
		defer m.agentSwitchWorkers.Done()
		recovered, err := m.recoverInterfaceTransitions(m.backgroundContext, transitionID)
		if err != nil {
			m.logger.Error("interface transition: deferred recovery failed", "sessionID", id, "error", err)
		} else if len(recovered) == 0 {
			// The exact obligation was cancelled/settled before the worker read it.
			m.agentOpMu.Lock()
			if m.deferredInterfaceRecovery[id] == transitionID {
				delete(m.deferredInterfaceRecovery, id)
			}
			m.agentOpMu.Unlock()
		}
	}()
}

func (m *Manager) allowAgentSwitchDecisionInput(id domain.SessionID, switchID domain.AgentSwitchID) {
	m.agentOpMu.Lock()
	defer m.agentOpMu.Unlock()
	if m.agentOperations[id] != agentOperationSwitch {
		return
	}
	if m.switchDecisionInput == nil {
		m.switchDecisionInput = make(map[domain.SessionID]domain.AgentSwitchID)
	}
	m.switchDecisionInput[id] = switchID
}

// closeAgentSwitchDecisionInput closes the temporary permission lane and waits
// for an already-admitted keystroke write to finish before source teardown.
func (m *Manager) closeAgentSwitchDecisionInput(ctx context.Context, id domain.SessionID, switchID domain.AgentSwitchID) error {
	m.agentOpMu.Lock()
	if current, ok := m.switchDecisionInput[id]; !ok || current != switchID {
		m.agentOpMu.Unlock()
		return nil
	}
	delete(m.switchDecisionInput, id)
	drained := m.inputDrained[id]
	m.agentOpMu.Unlock()
	if drained == nil {
		return nil
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *Manager) beginAgentSwitch(ctx context.Context, id domain.SessionID) error {
	if err := m.beginAgentOperation(ctx, id, agentOperationSwitch); err != nil {
		if errors.Is(err, errAgentOperationInProgress) {
			return ErrSwitchInProgress
		}
		return err
	}
	return nil
}

func (m *Manager) endAgentSwitch(id domain.SessionID) {
	m.endAgentOperation(id, agentOperationSwitch)
}

// retainAgentSwitch keeps the already-owned switch/input gate closed after an
// ambiguous external side effect. It also marks the gate as reclaimable by a
// later recovery pass; ordinary user switches cannot reuse it.
func (m *Manager) retainAgentSwitch(id domain.SessionID) {
	id = domain.SessionID(strings.TrimSpace(string(id)))
	m.agentOpMu.Lock()
	defer m.agentOpMu.Unlock()
	if m.agentOperations[id] != agentOperationSwitch {
		return
	}
	if m.retainedSwitches == nil {
		m.retainedSwitches = make(map[domain.SessionID]struct{})
	}
	m.retainedSwitches[id] = struct{}{}
}

// claimRetainedAgentSwitchForKill hands a retained switch gate to Kill. Kill
// tears down every controller the session has, so it resolves the ownership
// question the gate was holding; without this a switch whose source restore
// failed leaves the session impossible to archive or remove.
func (m *Manager) claimRetainedAgentSwitchForKill(id domain.SessionID) bool {
	id = domain.SessionID(strings.TrimSpace(string(id)))
	m.agentOpMu.Lock()
	defer m.agentOpMu.Unlock()
	if _, retained := m.retainedSwitches[id]; !retained || m.agentOperations[id] != agentOperationSwitch {
		return false
	}
	delete(m.retainedSwitches, id)
	delete(m.switchDecisionInput, id)
	m.agentOperations[id] = agentOperationKill
	return true
}

func (m *Manager) agentSwitchRetained(id domain.SessionID) bool {
	id = domain.SessionID(strings.TrimSpace(string(id)))
	m.agentOpMu.Lock()
	defer m.agentOpMu.Unlock()
	_, retained := m.retainedSwitches[id]
	return retained
}

// beginAgentSwitchRecovery acquires the switch gate on daemon boot, or
// reclaims a gate retained by an earlier inconclusive recovery attempt. It
// never re-enters a switch that is still executing normally.
func (m *Manager) beginAgentSwitchRecovery(ctx context.Context, id domain.SessionID) error {
	id = domain.SessionID(strings.TrimSpace(string(id)))
	if err := ctx.Err(); err != nil {
		return err
	}
	m.agentOpMu.Lock()
	if current, active := m.agentOperations[id]; active {
		if current == agentOperationSwitch {
			if _, retained := m.retainedSwitches[id]; retained {
				delete(m.retainedSwitches, id)
				m.agentOpMu.Unlock()
				return nil
			}
		}
		m.agentOpMu.Unlock()
		return ErrSwitchInProgress
	}
	if m.agentOperations == nil {
		m.agentOperations = make(map[domain.SessionID]agentOperationKind)
	}
	m.agentOperations[id] = agentOperationSwitch
	drained := m.inputDrained[id]
	m.agentOpMu.Unlock()

	if drained == nil {
		return nil
	}
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		m.endAgentSwitch(id)
		return ctx.Err()
	}
}

// releaseRetainedAgentSwitch closes a stale in-memory fence only when it was
// explicitly retained for recovery and no durable active saga remains.
func (m *Manager) releaseRetainedAgentSwitch(id domain.SessionID) {
	id = domain.SessionID(strings.TrimSpace(string(id)))
	m.agentOpMu.Lock()
	defer m.agentOpMu.Unlock()
	if _, retained := m.retainedSwitches[id]; !retained {
		return
	}
	delete(m.retainedSwitches, id)
	delete(m.agentOperations, id)
	m.resumeDeferredInterfaceRecoveryLocked(id)
}

// waitForResumeToEnd waits until an in-flight wake (a resume held while the
// provider reloads the conversation) ends, bounded so a wedged resume still
// returns an error instead of blocking a transition forever (#11472).
func (m *Manager) waitForResumeToEnd(ctx context.Context, id domain.SessionID) error {
	deadline := time.Now().Add(m.killResumeWaitLimit())
	for {
		m.agentOpMu.Lock()
		resuming := m.agentOperations[id] == agentOperationResume
		m.agentOpMu.Unlock()
		if !resuming {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrResumeInProgress
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (m *Manager) beginAgentResume(ctx context.Context, id domain.SessionID) error {
	waitCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	err := m.beginAgentOperation(waitCtx, id, agentOperationResume)
	if errors.Is(err, errAgentOperationInProgress) {
		m.agentOpMu.Lock()
		activeOperation := m.agentOperations[id]
		m.agentOpMu.Unlock()
		if activeOperation == agentOperationSwitch {
			return ErrSwitchInProgress
		}
		return ErrResumeInProgress
	}
	return err
}

func (m *Manager) endAgentResume(id domain.SessionID) {
	m.endAgentOperation(id, agentOperationResume)
}
