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
		ports.ErrChatUnsupported, ErrUnsupportedModel, ports.ErrAgentBinaryNotFound,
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
	m.scheduleLaunchAttempt(id, cause.Error())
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
	for _, id := range ids {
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
func (m *Manager) considerLaunchRetry(rec domain.SessionRecord) {
	if !launchRetryEligible(rec) {
		return
	}
	state := rec.ProvisionAttempts
	switch {
	case state == nil:
		// A failed start without attempt state either failed terminally (no
		// retry was ever armed) or predates the supervisor. An exited agent has
		// no prior state by definition. Arm a fresh episode for exits only,
		// while the exit is fresh — an old exit is a parked session, not a
		// flap to ride out.
		if rec.Activity.State == domain.ActivityExited && !rec.Activity.LastActivityAt.IsZero() &&
			m.clock().Sub(rec.Activity.LastActivityAt) <= launchRestartWindow {
			m.scheduleLaunchAttempt(rec.ID, "")
		}
	case state.Attempts >= state.Limit || state.Attempts >= launchRetryLimit:
		// The episode ran out; the session keeps its final error and Resume.
	case state.NextRetryAt == nil:
		// An attempt is marked running but the daemon died mid-flight. Re-arm
		// it now — nothing else will finish it.
		m.scheduleLaunchAttempt(rec.ID, state.LastError)
	case state.NextRetryAt.After(m.clock()):
		// Still inside the backoff; the pending worker will fire.
	default:
		m.scheduleLaunchAttempt(rec.ID, state.LastError)
	}
}

// launchRetryEligible re-states the durable guards behind the sweep's SQL so
// every schedule decision checks the same facts of the full record.
func launchRetryEligible(rec domain.SessionRecord) bool {
	if rec.IsTerminated || rec.IsTaskPreparation || rec.HibernatedAt != nil {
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
// the background worker that waits out the backoff and runs it.
func (m *Manager) scheduleLaunchAttempt(id domain.SessionID, lastError string) {
	ctx := m.backgroundContext
	rec, ok, err := m.store.GetSession(ctx, id)
	if err != nil || !ok || !launchRetryEligible(rec) {
		return
	}
	current := 0
	if state := rec.ProvisionAttempts; state != nil {
		current = state.Attempts
	}
	next, claimed := m.claimLaunchAttempt(id, current)
	if !claimed {
		return
	}
	backoff := launchRetryBackoff[min(next-1, len(launchRetryBackoff)-1)]
	nextAt := m.clock().Add(backoff)
	_ = m.store.SetSessionProvisionAttempts(ctx, id, &domain.SessionProvisionAttempts{
		Attempts: next, Limit: launchRetryLimit, LastError: lastError, NextRetryAt: &nextAt,
	}, m.clock())
	m.logger.Warn("launch retry: attempt scheduled",
		"sessionID", id, "attempt", next, "limit", launchRetryLimit, "backoff", backoff, "lastError", lastError)
	m.runInBackground(func() { m.runLaunchAttempt(id, next, lastError, backoff) })
}

// runLaunchAttempt waits out the backoff, re-checks the record, and restarts
// the session the way the user's Resume does. Its outcome arms the next
// attempt, marks the episode exhausted, or leaves the counter visible on a
// recovered session.
func (m *Manager) runLaunchAttempt(id domain.SessionID, attempt int, lastError string, backoff time.Duration) {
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
	if !launchRetryEligible(rec) {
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
	}
	_ = m.store.SetSessionProvisionAttempts(ctx, id, attemptState, m.clock())
	result, err := m.resumeWithLaunchRetry(ctx, id)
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
		_ = m.store.SetSessionProvisionAttempts(ctx, id, nil, m.clock())
		m.releaseLaunchAttempt(id)
		return
	}
	m.releaseLaunchAttempt(id)
	if errors.Is(err, ErrResumeInProgress) || errors.Is(err, ErrAgentNotExited) ||
		errors.Is(err, context.Canceled) {
		// Someone else is starting the session, or it was never really dead.
		// Do not spend the budget on that race.
		return
	}
	if attempt < launchRetryLimit && launchFailureRetryable(err) {
		m.scheduleLaunchAttempt(id, err.Error())
		return
	}
	// Exhausted (or a failure that cannot succeed on a retry): the session
	// keeps its visible final state and the Resume affordance.
	_ = m.store.SetSessionProvisionAttempts(ctx, id, &domain.SessionProvisionAttempts{
		Attempts: attempt, Limit: launchRetryLimit, LastError: err.Error(),
	}, m.clock())
	m.logger.Warn("launch retry: episode exhausted",
		"sessionID", id, "attempt", attempt, "limit", launchRetryLimit, "error", err)
}

// clearLaunchRetry drops the episode: a manual resume took over, so the
// counter starts fresh on the next failure.
func (m *Manager) clearLaunchRetry(ctx context.Context, id domain.SessionID) {
	m.releaseLaunchAttempt(id)
	_ = m.store.SetSessionProvisionAttempts(ctx, id, nil, m.clock())
}

// resumeWithLaunchRetry restarts the session exactly like the user's Resume.
// The seam field exists so tests can drive the state machine without the full
// chat resume machinery (which its own tests already cover); it is always nil
// in production.
func (m *Manager) resumeWithLaunchRetry(ctx context.Context, id domain.SessionID) (RestoreResult, error) {
	if m.launchRetryResume != nil {
		return RestoreResult{}, m.launchRetryResume(ctx, id)
	}
	return m.resumeAgentWithOperation(ctx, id, false, "launch retry")
}
