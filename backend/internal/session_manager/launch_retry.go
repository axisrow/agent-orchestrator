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
	m.scheduleLaunchRetryObserved(rec, cause)
}

// scheduleLaunchRetryObserved retains the exact row from the failure hook.
// A later generation with the same ID cannot inherit that failure.
func (m *Manager) scheduleLaunchRetryObserved(rec domain.SessionRecord, cause error) {
	if !retryableLaunchStage(cause) || !launchFailureRetryable(cause) {
		return
	}
	spent := 0
	// A closed episode does not hold the counter down: this failure is fresh
	// evidence, and the claim still bounds the attempt number.
	if state := rec.ProvisionAttempts; state != nil && !state.Done {
		spent = state.Attempts
	}
	m.scheduleLaunchAttemptObserved(rec, spent, cause.Error())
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
	attempt := m.dueLaunchAttempt(rec)
	if attempt == 0 {
		return
	}
	if attempt > launchRetryLimit {
		m.scheduleLaunchAttemptObserved(rec, attempt-1, "")
		return
	}
	// A sweep may have read the candidate just before a worker finished.
	// Claim first, then recheck so we cannot overwrite Done, another
	// generation's state, or a newer countdown with a stale reservation.
	claim := m.claimLaunchAttempt(rec.ID, attempt)
	if claim == nil {
		return
	}
	current, ok, err := m.store.GetSession(m.backgroundContext, rec.ID)
	if err != nil || !ok || !sameLaunchRetrySnapshot(rec, current) || m.dueLaunchAttempt(current) != attempt {
		m.releaseLaunchAttempt(claim)
		return
	}
	lastError := ""
	if state := current.ProvisionAttempts; state != nil {
		lastError = state.LastError
	}
	m.queueLaunchAttempt(claim, current, attempt, lastError)
}

// dueLaunchAttempt returns zero for parked exits, closed episodes and
// countdowns that have not elapsed. Interrupted attempts keep their number.
func (m *Manager) dueLaunchAttempt(rec domain.SessionRecord) int {
	if !m.launchRetryEligibleWithRecovery(rec) {
		return 0
	}
	if state := rec.ProvisionAttempts; state != nil {
		if !launchReservationOpen(state) {
			return 0
		}
		// A replacement terminal before its first provider acknowledgment
		// consumes one attempt. Proven acknowledgment earns a new episode.
		if state.SourceLaunchID != "" && state.SourceLaunchID != rec.Metadata.RuntimeLaunchID {
			// A missing or unrelated generation is not provider acknowledgment.
			if rec.Metadata.RuntimeLaunchID == "" || rec.Harness != domain.HarnessCodex || domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeTUI {
				return 0
			}
			if pending, _ := rec.CodexLaunchEvidence(); pending {
				return state.Attempts + 1
			}
			return 1
		}
		if state.NextRetryAt != nil && state.NextRetryAt.After(m.clock()) {
			return 0
		}
		return state.Attempts
	}
	if rec.Activity.State == domain.ActivityExited && !rec.Activity.LastActivityAt.IsZero() &&
		(m.clock().Sub(rec.Activity.LastActivityAt) <= launchRestartWindow || m.interruptedRecovery(rec)) {
		return 1
	}
	return 0
}

// An interrupted reservation at the limit still owns that last attempt (#608).
func launchReservationOpen(state *domain.SessionProvisionAttempts) bool {
	return state != nil && !state.Done && state.Attempts > 0 && state.Attempts <= launchRetryLimit &&
		(state.Limit <= 0 || state.Attempts <= state.Limit)
}

// launchRetryEligible re-states the durable guards behind the sweep's SQL so
// every schedule decision checks the same facts of the full record.
func launchRetryArchiveRequested(rec domain.SessionRecord) bool {
	return rec.ProvisionAttempts != nil && rec.ProvisionAttempts.ArchiveRequested
}

func launchRetryEligible(rec domain.SessionRecord) bool {
	if rec.IsTerminated || rec.IsTaskPreparation || rec.IsManualClaude() || rec.HibernatedAt != nil || launchRetryArchiveRequested(rec) {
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

// A manual resume can replace a pending countdown with another attempt
// of the same number. Pointer identity distinguishes the two episodes.
type launchRetryClaim struct {
	id domain.SessionID
}

func (m *Manager) claimLaunchAttempt(id domain.SessionID, next int) *launchRetryClaim {
	if next < 1 || next > launchRetryLimit {
		return nil
	}
	m.launchRetryMu.Lock()
	defer m.launchRetryMu.Unlock()
	if m.launchRetryPending[id] != nil {
		return nil
	}
	claim := &launchRetryClaim{id: id}
	m.launchRetryPending[id] = claim
	return claim
}

func (m *Manager) ownsLaunchAttempt(claim *launchRetryClaim) bool {
	m.launchRetryMu.Lock()
	defer m.launchRetryMu.Unlock()
	return m.launchRetryPending[claim.id] == claim
}

func (m *Manager) releaseLaunchAttempt(claim *launchRetryClaim) {
	m.launchRetryMu.Lock()
	defer m.launchRetryMu.Unlock()
	if m.launchRetryPending[claim.id] == claim {
		delete(m.launchRetryPending, claim.id)
	}
}

// Keep the ownership check and short durable write in the same critical
// section as manual clear. Never hold this lock while starting a runtime.
func (m *Manager) setLaunchAttempt(ctx context.Context, claim *launchRetryClaim, attempts *domain.SessionProvisionAttempts) (bool, error) {
	m.launchRetryMu.Lock()
	defer m.launchRetryMu.Unlock()
	if m.launchRetryPending[claim.id] != claim {
		return false, nil
	}
	return m.store.SetSessionProvisionAttemptsUnlessArchived(ctx, claim.id, attempts, m.clock())
}

// A successful retry may finish after a manual Resume replaced its claim.
// Only remove the exact interrupted generation's marker while ownership is held.
func (m *Manager) clearInterruptedRecoveryForClaim(claim *launchRetryClaim, rec domain.SessionRecord) error {
	m.launchRetryMu.Lock()
	defer m.launchRetryMu.Unlock()
	if m.launchRetryPending[claim.id] != claim || claim.id != rec.ID || !m.interruptedRecoveryIntentMatches(rec) {
		return nil
	}
	return m.clearInterruptedRecovery(rec.ID)
}

// scheduleLaunchAttempt persists the next attempt's visible state and starts
// the background worker that waits out the backoff and runs it. spent is the
// number of attempts the episode has already consumed; the attempt about to
// run is spent+1.
func (m *Manager) scheduleLaunchAttempt(id domain.SessionID, spent int, lastError string) {
	rec, ok, err := m.store.GetSession(m.backgroundContext, id)
	if err != nil || !ok {
		return
	}
	m.scheduleLaunchAttemptObserved(rec, spent, lastError)
}

func (m *Manager) scheduleLaunchAttemptObserved(observed domain.SessionRecord, spent int, lastError string) {
	next := spent + 1
	claim := m.claimLaunchAttempt(observed.ID, min(next, launchRetryLimit))
	if claim == nil {
		return
	}
	if next > launchRetryLimit {
		// Only the exact generation/reservation observed by this failure can
		// close the budget. This is serialized with manual clear and claim writes.
		defer m.releaseLaunchAttempt(claim)
		_, state, applied, err := m.setScheduledLaunchAttempt(m.backgroundContext, claim, observed, &domain.SessionProvisionAttempts{
			Attempts: spent, Limit: launchRetryLimit, LastError: lastError, Done: true,
		})
		if applied && err == nil {
			m.logger.Warn("launch retry: episode exhausted", "sessionID", observed.ID, "attempt", spent, "error", state.LastError)
		}
		return
	}
	m.queueLaunchAttempt(claim, observed, next, lastError)
}

// sameLaunchRetrySnapshot is deliberately insensitive to the latest exit-code
// evidence, but not to a replacement generation or changed retry reservation.
func sameLaunchRetrySnapshot(observed, current domain.SessionRecord) bool {
	if observed.ID != current.ID || !observed.CreatedAt.Equal(current.CreatedAt) ||
		observed.ControllerOwner() != current.ControllerOwner() || observed.Metadata.RuntimeLaunchID != current.Metadata.RuntimeLaunchID {
		return false
	}
	a, b := observed.ProvisionAttempts, current.ProvisionAttempts
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if a.Attempts != b.Attempts || a.Limit != b.Limit || a.Done != b.Done ||
		a.ArchiveRequested != b.ArchiveRequested || a.SourceLaunchID != b.SourceLaunchID {
		return false
	}
	if a.NextRetryAt == nil || b.NextRetryAt == nil {
		return a.NextRetryAt == nil && b.NextRetryAt == nil
	}
	return a.NextRetryAt.Equal(*b.NextRetryAt)
}

// Ordinary automatic terminal retries must not confuse acknowledgement with
// a resumable native identity. The pre-handshake launch remains passive;
// after acknowledgement only the exact current conversation may resume.
var errCodexRetryNativeUnavailable = fmt.Errorf("codex automatic retry requires current native conversation evidence: %w", ports.ErrNativeHistoryUnavailable)

// CodexRetryNativeHold reports the exact closed, current-generation recovery
// hold. The acknowledgement that made a passive retry unsafe must not hide
// its final failure. A later generation or ordinary acknowledged launch
// never inherits this presentation.
func CodexRetryNativeHold(rec domain.SessionRecord) bool {
	a := rec.ProvisionAttempts
	return rec.Harness == domain.HarnessCodex && domain.NormalizeSessionMode(rec.Mode) == domain.SessionModeTUI &&
		rec.Activity.State == domain.ActivityExited && a != nil && a.Done && a.SourceLaunchID != "" &&
		a.SourceLaunchID == rec.Metadata.RuntimeLaunchID && a.LastError == errCodexRetryNativeUnavailable.Error()
}

func codexAutomaticRetryPolicy(rec domain.SessionRecord, operation string, requireNativeHistory bool) (passive, native bool, err error) {
	if operation != "launch retry" || requireNativeHistory || rec.Harness != domain.HarnessCodex || domain.NormalizeSessionMode(rec.Mode) != domain.SessionModeTUI {
		return false, false, nil
	}
	meta := rec.Metadata
	if strings.TrimSpace(meta.RuntimeLaunchID) == "" {
		return false, false, errCodexRetryNativeUnavailable
	}
	if pending, _ := rec.CodexLaunchEvidence(); pending {
		return true, false, nil
	}
	if strings.TrimSpace(meta.AgentSessionID) == "" || meta.AgentSessionIDLaunchID != meta.RuntimeLaunchID {
		return false, false, errCodexRetryNativeUnavailable
	}
	return false, true, nil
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

// The final reservation read and write are one claim-owned critical section.
// No runtime or provider work happens while the mutex is held.
func (m *Manager) setScheduledLaunchAttempt(ctx context.Context, claim *launchRetryClaim, observed domain.SessionRecord, attempts *domain.SessionProvisionAttempts) (domain.SessionRecord, *domain.SessionProvisionAttempts, bool, error) {
	m.launchRetryMu.Lock()
	defer m.launchRetryMu.Unlock()
	if m.launchRetryPending[claim.id] != claim {
		return domain.SessionRecord{}, nil, false, nil
	}
	current, ok, err := m.store.GetSession(ctx, claim.id)
	if err != nil || !ok || !sameLaunchRetrySnapshot(observed, current) || !m.launchRetryEligibleWithRecovery(current) {
		return current, nil, false, err
	}
	if attempts.Done && (current.ProvisionAttempts == nil || current.ProvisionAttempts.Done || current.ProvisionAttempts.Attempts != attempts.Attempts) {
		return current, nil, false, nil
	}
	if pending, _ := current.CodexLaunchEvidence(); pending && !current.RuntimeReleased() {
		attempts.SourceLaunchID = current.Metadata.RuntimeLaunchID
		attempts.LastError = codexExitError(current)
	}
	applied, err := m.store.SetSessionProvisionAttemptsUnlessArchived(ctx, claim.id, attempts, m.clock())
	return current, attempts, applied, err
}

// queueLaunchAttempt takes ownership of the caller's pending claim.
func (m *Manager) queueLaunchAttempt(claim *launchRetryClaim, rec domain.SessionRecord, next int, lastError string) {
	ctx, id := m.backgroundContext, rec.ID
	backoff := launchRetryBackoff[min(next-1, len(launchRetryBackoff)-1)]
	nextAt := m.clock().Add(backoff)
	current, state, applied, err := m.setScheduledLaunchAttempt(ctx, claim, rec, &domain.SessionProvisionAttempts{
		Attempts: next, Limit: launchRetryLimit, LastError: lastError, NextRetryAt: &nextAt,
	})
	if err != nil || !applied {
		m.releaseLaunchAttempt(claim)
		return
	}
	m.logger.Warn("launch retry: attempt scheduled",
		"sessionID", id, "attempt", next, "limit", launchRetryLimit, "backoff", backoff, "lastError", state.LastError)
	startupRecovery := m.interruptedRecovery(current)
	m.runInBackground(func() { m.runLaunchAttempt(claim, next, state.LastError, backoff, startupRecovery) })
}

// runLaunchAttempt waits out the backoff, re-checks the record, and restarts
// the session the way the user's Resume does. Its outcome arms the next
// attempt, marks the episode exhausted, or leaves the counter visible on a
// recovered session.
func (m *Manager) runLaunchAttempt(claim *launchRetryClaim, attempt int, lastError string, backoff time.Duration, startupRecovery bool) {
	id := claim.id
	timer := time.NewTimer(backoff)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-m.backgroundContext.Done():
		m.releaseLaunchAttempt(claim)
		return
	}
	ctx := m.backgroundContext
	rec, ok, err := m.store.GetSession(ctx, id)
	if err != nil || !ok {
		m.releaseLaunchAttempt(claim)
		return
	}
	if !m.ownsLaunchAttempt(claim) || (startupRecovery && (!m.interruptedRecovery(rec) || !m.launchRetryEligibleWithRecovery(rec))) ||
		(!startupRecovery && (!launchRetryEligible(rec) || m.directRuntimeEvidenceUnproven(rec))) ||
		rec.ProvisionAttempts == nil || rec.ProvisionAttempts.Done || rec.ProvisionAttempts.Attempts != attempt ||
		(rec.ProvisionAttempts.SourceLaunchID != "" && rec.ProvisionAttempts.SourceLaunchID != rec.Metadata.RuntimeLaunchID) {
		// The session recovered, was terminated, or was stopped on purpose
		// while we waited; nothing to do.
		m.releaseLaunchAttempt(claim)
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
	current, state, applied, err := m.setScheduledLaunchAttempt(ctx, claim, rec, attemptState)
	if err != nil || !applied {
		m.releaseLaunchAttempt(claim)
		return
	}
	rec, attemptState = current, state
	// The reservation write cleared the countdown. Fence final settlement
	// against that exact written state, not the pre-write countdown.
	rec.ProvisionAttempts = attemptState
	result, err := m.resumeWithLaunchRetry(ctx, claim, attempt, startupRecovery)
	if !m.ownsLaunchAttempt(claim) {
		return
	}
	if attemptState.SourceLaunchID != "" && (err == nil || errors.Is(err, ErrAgentNotExited)) {
		// A native PTY allocation or a liveness-only response is not a
		// provider acknowledgment. Keep this durable budget for its next exit.
		m.releaseLaunchAttempt(claim)
		return
	}
	if err == nil {
		if result.Session.ProvisionState == domain.SessionProvisionProvisioning {
			// The retry rebuilt the start in the background; that spawn's own
			// outcome resolves the episode (success clears the counter below,
			// a failure re-arms through the failure hook).
			m.releaseLaunchAttempt(claim)
			return
		}
		if startupRecovery {
			if err := m.clearInterruptedRecoveryForClaim(claim, rec); err != nil {
				m.logger.Warn("clear startup recovery intent", "sessionID", id, "error", err)
			}
		}
		// Resume can return an already exited generation, or an idle
		// snapshot just before exit. Keep the claim and budget until the
		// same launch survives one initial backoff interval (2s).
		resumed := result.Session
		if resumed.ProvisionState == domain.SessionProvisionReady && resumed.Activity.State != domain.ActivityExited {
			timer.Reset(launchRetryBackoff[0])
			select {
			case <-timer.C:
			case <-ctx.Done():
				m.releaseLaunchAttempt(claim)
				return
			}
			current, found, readErr := m.store.GetSession(ctx, id)
			if readErr != nil || !found || !m.ownsLaunchAttempt(claim) || current.Metadata.RuntimeLaunchID != resumed.Metadata.RuntimeLaunchID ||
				current.Metadata.ControllerGeneration != resumed.Metadata.ControllerGeneration ||
				current.ProvisionAttempts == nil || current.ProvisionAttempts.Done || current.ProvisionAttempts.Attempts != attempt {
				// A newer launch or a manual operation owns its own outcome.
				m.releaseLaunchAttempt(claim)
				return
			}
			resumed = current
		}
		if resumed.ProvisionState == domain.SessionProvisionReady && resumed.Activity.State == domain.ActivityExited && launchRetryEligible(resumed) {
			err = errors.New("agent exited during automatic resume")
		}
	}
	if err == nil {
		// Recovered. The episode ends: the counter clears, so a later exit of
		// the same session starts a fresh budget, and the pane shows a working
		// session rather than a stale "attempt N".
		_, _ = m.setLaunchAttempt(ctx, claim, nil)
		m.releaseLaunchAttempt(claim)
		return
	}
	if errors.Is(err, ErrAgentNotExited) {
		defer m.releaseLaunchAttempt(claim)
		// The agent is provably alive: the episode is over because it
		// recovered, not because it failed. Clear the counter so the healthy
		// session carries no stale attempt state.
		_, _ = m.setLaunchAttempt(ctx, claim, nil)
		return
	}
	if errors.Is(err, ports.ErrPersistedSessionRuntimeUnproven) {
		// No provider was launched. Preserve the existing episode and let the
		// exact evidence fence prevent the supervisor from rearming it.
		m.releaseLaunchAttempt(claim)
		return
	}
	if errors.Is(err, ErrResumeInProgress) || errors.Is(err, context.Canceled) {
		m.releaseLaunchAttempt(claim)
		// Someone else is starting the session. Leave the payload exactly as
		// the attempt left it — a mid-flight episode another writer owns — so
		// the sweep neither re-arms behind their back nor ratchets the counter
		// on every tick. If their start fails, its own failure re-arms us.
		return
	}
	failure := err.Error()
	if errors.Is(err, errCodexRetryNativeUnavailable) {
		// An acknowledged turn without matching history must not be replayed.
		failure = errCodexRetryNativeUnavailable.Error()
	} else if attemptState.SourceLaunchID != "" {
		// Never publish adapter argv/environment through a Codex startup failure.
		failure = codexExitError(rec)
		if failure == "" {
			failure = "Codex launch ended before its current generation was acknowledged."
		}
	}
	if attempt < launchRetryLimit && launchFailureRetryable(err) {
		// Hand the existing claim directly to the next countdown.
		current, ok, readErr := m.store.GetSession(ctx, id)
		if readErr != nil || !ok || !m.launchRetryEligibleWithRecovery(current) ||
			(attemptState.SourceLaunchID != "" && current.Metadata.RuntimeLaunchID != rec.Metadata.RuntimeLaunchID) {
			m.releaseLaunchAttempt(claim)
			return
		}
		m.queueLaunchAttempt(claim, current, attempt+1, failure)
		return
	}
	defer m.releaseLaunchAttempt(claim)
	// The episode closes here: the budget ran out, or the failure cannot
	// succeed on a retry. The session keeps its visible final state and the
	// Resume affordance, and no sweep re-arms the episode.
	finalState := &domain.SessionProvisionAttempts{
		Attempts: attempt, Limit: launchRetryLimit, SourceLaunchID: attemptState.SourceLaunchID, LastError: failure, Done: true,
	}
	if errors.Is(err, errCodexRetryNativeUnavailable) {
		// Recheck the exact observed generation before closing this held retry,
		// including a legacy reservation without SourceLaunchID.
		if finalState.SourceLaunchID == "" {
			finalState.SourceLaunchID = rec.Metadata.RuntimeLaunchID
		}
		_, state, applied, writeErr := m.setScheduledLaunchAttempt(ctx, claim, rec, finalState)
		if writeErr != nil || !applied {
			return
		}
		failure = state.LastError
	} else if attemptState.SourceLaunchID != "" {
		// If another generation appeared, its next sweep must account for its
		// own exit and evidence; the old callback cannot close its budget.
		current, ok, readErr := m.store.GetSession(ctx, id)
		if readErr != nil || !ok || current.Metadata.RuntimeLaunchID != rec.Metadata.RuntimeLaunchID {
			return
		}
		_, state, applied, writeErr := m.setScheduledLaunchAttempt(ctx, claim, current, finalState)
		if writeErr != nil || !applied {
			return
		}
		failure = state.LastError
	} else {
		applied, writeErr := m.setLaunchAttempt(ctx, claim, finalState)
		if writeErr != nil || !applied {
			return
		}
	}
	m.logger.Warn("launch retry: episode exhausted",
		"sessionID", id, "attempt", attempt, "limit", launchRetryLimit, "error", failure)
}

// clearLaunchRetry drops the episode: a manual resume took over, so the
// counter starts fresh on the next failure.
func (m *Manager) clearLaunchRetry(ctx context.Context, id domain.SessionID) error {
	m.launchRetryMu.Lock()
	defer m.launchRetryMu.Unlock()
	if err := m.store.SetSessionProvisionAttempts(ctx, id, nil, m.clock()); err != nil {
		return err
	}
	delete(m.launchRetryPending, id)
	return nil
}

// resumeWithLaunchRetry restarts the session exactly like the user's Resume.
// The seam field exists so tests can drive the state machine without the full
// chat resume machinery (which its own tests already cover); it is always nil
// in production. attempt names the attempt the supervisor is running.
func (m *Manager) resumeWithLaunchRetry(ctx context.Context, claim *launchRetryClaim, attempt int, startupRecovery bool) (RestoreResult, error) {
	if !m.ownsLaunchAttempt(claim) {
		return RestoreResult{}, context.Canceled
	}
	id := claim.id
	if m.launchRetryResume != nil {
		return m.launchRetryResume(ctx, id, attempt)
	}
	if startupRecovery {
		return m.resumeAgentWithOperationClaim(ctx, id, true, "startup crash recovery", false, claim)
	}
	return m.resumeAgentWithOperationClaim(ctx, id, false, "launch retry", false, claim)
}
