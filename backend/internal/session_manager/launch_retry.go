package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// A transient launch failure used to land as a terminal-looking "AGENT
// EXITED"/failed card with no visible recovery, so a user resumed by hand
// through a flap the daemon could have ridden out (#439). The launch-retry
// supervisor restarts eligible sessions on its own, with a backoff and a
// visible attempt counter (ProvisionAttempts) the pane can render as
// "attempt N of M". Final failure — and the Resume affordance — arrive only
// once the budget is spent.

const (
	// launchRetryLimit is the attempt budget per episode. AGENT EXITED / the
	// failed card become final only once every attempt has run; Resume stays.
	// ponytail: quits typed inside the agent's own UI are indistinguishable
	// from crashes at this layer, so they also consume the budget — bounded at
	// three visible relaunches; a durable exit-reason event is the upgrade path.
	launchRetryLimit = 3
)

// launchRetryBackoff is the wait before the first, second and third attempt.
// A var so tests can run a whole episode without sleeping.
var launchRetryBackoff = []time.Duration{2 * time.Second, 5 * time.Second, 10 * time.Second}

// launchRestartWindow bounds a fresh episode: only an exit this fresh is one
// the supervisor may react to on its own. Older exits are sessions the user
// parked — restarted en masse after a daemon boot they would read as the
// daemon coming back to life on its own. Supervised episodes (attempt state
// on the row) survive the window: their budget is already bounded.
const launchRestartWindow = 10 * time.Minute

// launchFailureRetryable classifies a start failure. Timeouts and connection
// failures retry; configuration problems (unknown model, missing binary, bad
// credentials, unsupported mode) cannot succeed on a retry and fail fast.
// Unknown shapes retry: a bounded budget is cheaper than showing a dead
// session for a transient outage the caller could not classify.
func launchFailureRetryable(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		// A deliberate stop is not a failure to retry.
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	for _, sentinel := range []error{
		ports.ErrChatUnsupported, ErrUnsupportedModel, ports.ErrAgentBinaryNotFound, ports.ErrNativeHistoryUnavailable,
		ports.ErrChatPermissionModeUnsupported, ports.ErrSessionOpenElsewhere,
		ErrIncompleteHandle, ErrTerminated,
	} {
		if errors.Is(err, sentinel) {
			return false
		}
	}
	text := strings.ToLower(err.Error())
	for _, marker := range []string{
		"unknown model", "unsupported model", "not supported", "not logged in",
		"unauthorized", "forbidden", "invalid api key", "invalid_api_key",
		"no such file", "executable file not found", "permission denied",
		"invalid model", "unknown harness",
	} {
		if strings.Contains(text, marker) {
			return false
		}
	}
	return true
}

// retryableLaunchStage reports whether the failed spawn stage can succeed on a
// retry. Controller start and queue delivery talk to the provider (transient
// outages live there); workspace, setup and attachment stages replay
// deterministic local facts, so retrying them only repeats the failure.
func retryableLaunchStage(err error) bool {
	return errors.Is(err, ErrChatController) || errors.Is(err, ErrSpawnDeliverPrompt)
}

// scheduleLaunchRetry arms an automatic retry after an asynchronous Chat start
// failed at a retryable stage with a retryable cause.
func (m *Manager) scheduleLaunchRetry(id domain.SessionID, cause error) {
	if !retryableLaunchStage(cause) || !launchFailureRetryable(cause) {
		return
	}
	rec, ok, err := m.store.GetSession(m.backgroundContext, id)
	if err != nil || !ok {
		return
	}
	spent := 0
	// A closed episode does not hold the counter down: this failure is fresh
	// evidence, and the claim still bounds the attempt number.
	if state := rec.ProvisionAttempts; state != nil && !state.Done {
		spent = state.Attempts
	}
	m.scheduleLaunchAttempt(rec, spent, cause.Error())
}

// AutoRestartLaunches sweeps for sessions the supervisor may have to restart:
// a failed start whose retry is due, or an agent that exited without AO having
// released its terminal on purpose. The daemon runs it on a short ticker; it
// also re-arms schedules lost to a daemon restart. Each candidate's full
// record is re-checked here.
func (m *Manager) AutoRestartLaunches(ctx context.Context) error {
	ids, err := m.store.ListLaunchRetryCandidates(ctx)
	if err != nil {
		return fmt.Errorf("list launch retry candidates: %w", err)
	}
	ids = append(ids, m.interruptedRecoveryIDs()...)
	seen := make(map[domain.SessionID]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if ctx.Err() != nil {
			return ctx.Err()
		}
		rec, ok, err := m.store.GetSession(ctx, id)
		if err != nil {
			m.logger.Warn("launch retry: candidate lookup failed", "sessionID", id, "error", err)
			continue
		}
		if ok {
			m.considerLaunchRetry(rec)
		}
	}
	return nil
}

// considerLaunchRetry decides for one candidate whether an attempt is due.
// The payload's Done flag closes an episode unambiguously: only scheduled or
// mid-flight episodes are ever re-armed here, never one that gave up.
func (m *Manager) considerLaunchRetry(rec domain.SessionRecord) {
	if !m.launchRetryEligibleWithRecovery(rec) {
		return
	}
	state := rec.ProvisionAttempts
	if state == nil {
		// A failed start without attempt state either failed terminally (no
		// retry was ever armed) or predates the supervisor. An exited agent has
		// no prior state by definition. Arm a fresh episode for exits only,
		// while the exit is fresh — an old exit is a parked session, not a
		// flap to ride out.
		if rec.Activity.State == domain.ActivityExited && !rec.Activity.LastActivityAt.IsZero() &&
			(m.clock().Sub(rec.Activity.LastActivityAt) <= launchRestartWindow || m.interruptedRecovery(rec)) {
			m.scheduleLaunchAttempt(rec, 0, "")
		}
		return
	}
	if state.Done || state.Attempts > launchRetryLimit ||
		(state.Limit > 0 && state.Attempts > state.Limit) {
		// The episode closed: the session keeps its final error and Resume.
		// An un-done episode at the limit still owns its last reserved
		// attempt — the re-arms below re-run the SAME attempt, and the claim
		// keeps the counter at the limit, so nothing here starts a fourth.
		return
	}
	// A changed launch proves the reserved restart committed. Only provider
	// evidence earns a new budget. An unchanged generation retains #608's
	// interrupted reservation semantics.
	if state.SourceLaunchID != "" && state.SourceLaunchID != rec.Metadata.RuntimeLaunchID {
		spent := state.Attempts
		if pending, _ := rec.CodexLaunchEvidence(); !pending {
			spent = 0
		}
		m.scheduleLaunchAttempt(rec, spent, "")
		return
	}
	if state.NextRetryAt != nil && state.NextRetryAt.After(m.clock()) {
		// Still inside the backoff; the pending worker will fire.
		return
	}
	if state.NextRetryAt == nil {
		// An attempt is marked running but the daemon died mid-flight. Re-run
		// the SAME attempt now — nothing else will finish it, and the budget
		// should not pay twice for one interrupted attempt.
		m.scheduleLaunchAttempt(rec, state.Attempts-1, state.LastError)
		return
	}
	// Scheduled and due.
	m.scheduleLaunchAttempt(rec, state.Attempts-1, state.LastError)
}

func codexExitError(rec domain.SessionRecord) string {
	pending, code := rec.CodexLaunchEvidence()
	if !pending {
		return ""
	}
	reason := "exit code unavailable"
	if code != nil {
		reason = fmt.Sprintf("exit code %d", *code)
	}
	return fmt.Sprintf("Codex exited before session identity or prompt acknowledgement (launch %s, %s). Check the terminal and resume manually.", rec.Metadata.RuntimeLaunchID, reason)
}

// launchRetryEligible re-states the durable guards behind the sweep's SQL so
// every schedule decision checks the same facts of the full record.
func launchRetryArchiveRequested(rec domain.SessionRecord) bool {
	return rec.ProvisionAttempts != nil && rec.ProvisionAttempts.ArchiveRequested
}

func launchRetryEligible(rec domain.SessionRecord) bool {
	if rec.IsTerminated || rec.IsTaskPreparation || rec.HibernatedAt != nil || launchRetryArchiveRequested(rec) {
		return false
	}
	if rec.Kind != domain.KindWorker && rec.Kind != domain.KindOrchestrator {
		return false
	}
	switch domain.NormalizeSessionMode(rec.Mode) {
	case domain.SessionModeChat, domain.SessionModeTUI:
	default:
		return false
	}
	if rec.ProvisionState == domain.SessionProvisionFailed &&
		domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeChat {
		// A failed terminal-mode start has no rebuild path; resume handles
		// those only once the start itself succeeded.
		return false
	}
	// A released terminal launch was ended by AO on purpose (stop, version
	// refresh, update handoff): its own flow restarts it, not this supervisor.
	if rec.Activity.State == domain.ActivityExited && rec.RuntimeReleased() {
		return false
	}
	return rec.ProvisionState == domain.SessionProvisionFailed || rec.Activity.State == domain.ActivityExited
}

// claimLaunchAttempt reserves the right to run the next attempt for id,
// returning its attempt number. False means an attempt is already scheduled or
// running, or the budget is spent.
func (m *Manager) claimLaunchAttempt(id domain.SessionID, current int) (int, bool) {
	next := current + 1
	if next > launchRetryLimit {
		return 0, false
	}
	m.launchRetryMu.Lock()
	defer m.launchRetryMu.Unlock()
	if m.launchRetryPending[id] {
		return 0, false
	}
	m.launchRetryPending[id] = true
	return next, true
}

// releaseLaunchAttempt marks no attempt as pending for id.
func (m *Manager) releaseLaunchAttempt(id domain.SessionID) {
	m.launchRetryMu.Lock()
	delete(m.launchRetryPending, id)
	m.launchRetryMu.Unlock()
}

// scheduleLaunchAttempt persists the next attempt's visible state and starts
// the background worker that waits out the backoff and runs it. spent is the
// number of attempts the episode has already consumed; the attempt about to
// run is spent+1.
func (m *Manager) scheduleLaunchAttempt(observed domain.SessionRecord, spent int, lastError string) {
	id := observed.ID
	ctx := m.backgroundContext
	rec, ok, err := m.store.GetSession(ctx, id)
	if err != nil || !ok || !m.launchRetryEligibleWithRecovery(rec) {
		return
	}
	// A delayed sweep may still carry an earlier exit after a fast restart
	// has already completed and exited. Never overwrite the newer budget.
	if observed.Metadata.RuntimeLaunchID != rec.Metadata.RuntimeLaunchID {
		return
	}
	source := ""
	if pending, _ := rec.CodexLaunchEvidence(); pending && !rec.RuntimeReleased() {
		source = rec.Metadata.RuntimeLaunchID
		// The exit code may have arrived since the sweep read this launch.
		lastError = codexExitError(rec)
	}
	if spent+1 > launchRetryLimit {
		// The budget ran out between attempts — the last failure arrived
		// through the spawn's own failure hook after a handed-off start.
		// Close the episode so no sweep reads the row as mid-flight forever.
		if state := rec.ProvisionAttempts; state == nil || !state.Done {
			applied, err := m.store.SetSessionProvisionAttemptsUnlessArchived(ctx, id, &domain.SessionProvisionAttempts{
				SourceLaunchID: source, Attempts: spent, Limit: launchRetryLimit, LastError: lastError, Done: true,
			}, m.clock())
			if applied && err == nil {
				m.logger.Warn("launch retry: episode exhausted", "sessionID", id, "attempt", spent, "error", lastError)
			}
		}
		return
	}
	next, claimed := m.claimLaunchAttempt(id, spent)
	if !claimed {
		return
	}
	backoff := launchRetryBackoff[min(next-1, len(launchRetryBackoff)-1)]
	nextAt := m.clock().Add(backoff)
	if applied, err := m.store.SetSessionProvisionAttemptsUnlessArchived(ctx, id, &domain.SessionProvisionAttempts{
		SourceLaunchID: source, Attempts: next, Limit: launchRetryLimit, LastError: lastError, NextRetryAt: &nextAt,
	}, m.clock()); err != nil || !applied {
		m.releaseLaunchAttempt(id)
		return
	}
	m.logger.Warn("launch retry: attempt scheduled",
		"sessionID", id, "attempt", next, "limit", launchRetryLimit, "backoff", backoff, "lastError", lastError)
	startupRecovery := m.interruptedRecovery(rec)
	m.runInBackground(func() { m.runLaunchAttempt(id, next, lastError, backoff, startupRecovery) })
}

// runLaunchAttempt waits out the backoff, re-checks the record, and restarts
// the session the way the user's Resume does. Its outcome arms the next
// attempt, marks the episode exhausted, or leaves the counter visible on a
// recovered session.
func (m *Manager) runLaunchAttempt(id domain.SessionID, attempt int, lastError string, backoff time.Duration, startupRecovery bool) {
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-m.backgroundContext.Done():
		m.releaseLaunchAttempt(id)
		return
	}
	ctx := m.backgroundContext
	rec, ok, err := m.store.GetSession(ctx, id)
	if err != nil || !ok {
		m.releaseLaunchAttempt(id)
		return
	}
	if (startupRecovery && (!m.interruptedRecovery(rec) || !m.launchRetryEligibleWithRecovery(rec))) ||
		(!startupRecovery && !launchRetryEligible(rec)) || rec.ProvisionAttempts == nil || rec.ProvisionAttempts.Done || rec.ProvisionAttempts.Attempts != attempt ||
		(rec.ProvisionAttempts.SourceLaunchID != "" && rec.ProvisionAttempts.SourceLaunchID != rec.Metadata.RuntimeLaunchID) {
		// The session recovered, was terminated, or was stopped on purpose
		// while we waited; nothing to do.
		m.releaseLaunchAttempt(id)
		return
	}
	// Clear the countdown while the attempt runs, so the pane shows an active
	// attempt rather than a stale "next retry in". The attempt number was
	// bounded by the claim, so the persisted count needs no re-check here: the
	// schedule-time write names the attempt this worker owns.
	attemptState := &domain.SessionProvisionAttempts{
		Attempts: attempt, Limit: launchRetryLimit, LastError: lastError,
		SourceLaunchID: rec.ProvisionAttempts.SourceLaunchID,
	}
	if applied, err := m.store.SetSessionProvisionAttemptsUnlessArchived(ctx, id, attemptState, m.clock()); err != nil || !applied {
		m.releaseLaunchAttempt(id)
		return
	}
	result, err := m.resumeWithLaunchRetry(ctx, id, attempt, startupRecovery)
	if attemptState.SourceLaunchID != "" && (err == nil || errors.Is(err, ErrAgentNotExited)) {
		// Keep the reservation through PTY startup, including a liveness-only
		// reconciliation. The next exit is charged against this generation.
		m.releaseLaunchAttempt(id)
		return
	}
	if err == nil {
		if result.Session.ProvisionState == domain.SessionProvisionProvisioning {
			// The retry rebuilt the start in the background; that spawn's own
			// outcome resolves the episode (success clears the counter below,
			// a failure re-arms through the failure hook).
			m.releaseLaunchAttempt(id)
			return
		}
		// Recovered. The episode ends: the counter clears, so a later exit of
		// the same session starts a fresh budget, and the pane shows a working
		// session rather than a stale "attempt N".
		_, _ = m.store.SetSessionProvisionAttemptsUnlessArchived(ctx, id, nil, m.clock())
		if startupRecovery {
			if err := m.clearInterruptedRecovery(id); err != nil {
				m.logger.Warn("clear startup recovery intent", "sessionID", id, "error", err)
			}
		}
		m.releaseLaunchAttempt(id)
		return
	}
	m.releaseLaunchAttempt(id)
	if errors.Is(err, ErrAgentNotExited) {
		// The agent is provably alive: the episode is over because it
		// recovered, not because it failed. Clear the counter so the healthy
		// session carries no stale attempt state.
		_, _ = m.store.SetSessionProvisionAttemptsUnlessArchived(ctx, id, nil, m.clock())
		return
	}
	if errors.Is(err, ErrResumeInProgress) || errors.Is(err, context.Canceled) {
		// Someone else is starting the session. Leave the payload exactly as
		// the attempt left it — a mid-flight episode another writer owns — so
		// the sweep neither re-arms behind their back nor ratchets the counter
		// on every tick. If their start fails, its own failure re-arms us.
		return
	}
	failure := err.Error()
	if attemptState.SourceLaunchID != "" {
		// Adapter errors can contain argv or environment values. Only publish
		// the supervisor's generation-scoped diagnostic for this path.
		failure = codexExitError(rec)
	}
	if attempt < launchRetryLimit && launchFailureRetryable(err) {
		m.scheduleLaunchAttempt(rec, attempt, failure)
		return
	}
	// The episode closes here: the budget ran out, or the failure cannot
	// succeed on a retry. The session keeps its visible final state and the
	// Resume affordance, and no sweep re-arms the episode.
	_, _ = m.store.SetSessionProvisionAttemptsUnlessArchived(ctx, id, &domain.SessionProvisionAttempts{
		Attempts: attempt, Limit: launchRetryLimit, SourceLaunchID: attemptState.SourceLaunchID, LastError: failure, Done: true,
	}, m.clock())
	m.logger.Warn("launch retry: episode exhausted",
		"sessionID", id, "attempt", attempt, "limit", launchRetryLimit, "error", failure)
}

// clearLaunchRetry drops the episode: a manual resume took over, so the
// counter starts fresh on the next failure.
func (m *Manager) clearLaunchRetry(ctx context.Context, id domain.SessionID) error {
	if err := m.store.SetSessionProvisionAttempts(ctx, id, nil, m.clock()); err != nil {
		return err
	}
	m.releaseLaunchAttempt(id)
	return nil
}

// resumeWithLaunchRetry restarts the session exactly like the user's Resume.
// The seam field exists so tests can drive the state machine without the full
// chat resume machinery (which its own tests already cover); it is always nil
// in production. attempt names the attempt the supervisor is running.
func (m *Manager) resumeWithLaunchRetry(ctx context.Context, id domain.SessionID, attempt int, startupRecovery bool) (RestoreResult, error) {
	if m.launchRetryResume != nil {
		return RestoreResult{}, m.launchRetryResume(ctx, id, attempt)
	}
	if startupRecovery {
		return m.resumeAgentWithOperation(ctx, id, true, "startup crash recovery", false)
	}
	return m.resumeAgentWithOperation(ctx, id, false, "launch retry", false)
}
