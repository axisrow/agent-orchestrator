package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	browsersvc "github.com/aoagents/agent-orchestrator/backend/internal/service/browser"
)

// withZeroLaunchRetryBackoff removes the supervisor's waits so a whole retry
// episode runs through the deferred queue without sleeping.
func withZeroLaunchRetryBackoff(t *testing.T) {
	t.Helper()
	original := launchRetryBackoff
	launchRetryBackoff = []time.Duration{0, 0, 0}
	t.Cleanup(func() { launchRetryBackoff = original })
}

// errRoutingTimeout is the failure shape from #439: the provider's own
// discovery times out at controller start.
var errRoutingTimeout = errors.New("account/read failed: workspace routing discovery timed out (code -32603)")

// A transient controller-start failure retries on its own and recovers the
// session, with the attempt state visible while the supervisor works (#439).
func TestSpawnAsyncChatTransientLaunchFailureAutoRetries(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{startErrs: []error{errRoutingTimeout}}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)

	rec, _, _, err := m.Spawn(context.Background(), asyncChatSpawnConfig("do the thing"))
	if err != nil {
		t.Fatal(err)
	}
	runInitialSpawn := (*deferred)[0]
	*deferred = (*deferred)[1:]
	runInitialSpawn()
	failed := st.sessions[rec.ID]
	if failed.ProvisionState != domain.SessionProvisionFailed {
		t.Fatalf("provision state = %q, want failed", failed.ProvisionState)
	}
	if failed.ProvisionAttempts == nil || failed.ProvisionAttempts.Attempts != 1 ||
		failed.ProvisionAttempts.NextRetryAt == nil {
		t.Fatalf("attempt state = %+v, want attempt 1 with a next-retry time", failed.ProvisionAttempts)
	}
	if failed.IsTerminated {
		t.Fatal("failed start terminated the session")
	}

	// The scheduled attempt reuses the Resume path and rebuilds the start.
	for len(*deferred) > 0 {
		(*deferred)[0]()
		*deferred = (*deferred)[1:]
	}
	recovered := st.sessions[rec.ID]
	if recovered.ProvisionState != domain.SessionProvisionReady {
		t.Fatalf("provision state after auto retry = %q, want ready", recovered.ProvisionState)
	}
	if len(launcher.started) != 2 {
		t.Fatalf("controller starts = %d, want the failed attempt plus the retry", len(launcher.started))
	}
	// The episode ended with the recovery: the counter clears, so a later exit
	// of this session starts a fresh budget.
	if state := recovered.ProvisionAttempts; state != nil {
		t.Fatalf("attempt state after recovery = %+v, want cleared", state)
	}
}

// Every automatic attempt fails: the episode exhausts its budget, the failed
// session stays resumable with the final error visible, and nothing retries
// behind the user's back afterwards.
func TestSpawnAsyncChatTransientLaunchFailureExhaustsAttempts(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{startErrs: []error{errRoutingTimeout, errRoutingTimeout, errRoutingTimeout, errRoutingTimeout}}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)

	rec, _, _, err := m.Spawn(context.Background(), asyncChatSpawnConfig("do the thing"))
	if err != nil {
		t.Fatal(err)
	}
	runInitialSpawn := (*deferred)[0]
	*deferred = (*deferred)[1:]
	runInitialSpawn()
	drainDeferred(deferred)
	final := st.sessions[rec.ID]
	if final.ProvisionState != domain.SessionProvisionFailed {
		t.Fatalf("provision state = %q, want failed after the budget ran out", final.ProvisionState)
	}
	if state := final.ProvisionAttempts; state == nil || state.Attempts != launchRetryLimit ||
		state.Limit != launchRetryLimit || state.NextRetryAt != nil || !state.Done {
		t.Fatalf("attempt state = %+v, want exhausted %d of %d without a countdown, done", state, launchRetryLimit, launchRetryLimit)
	}
	if final.IsTerminated {
		t.Fatal("exhausted episode terminated the session; Resume must stay")
	}
	if len(launcher.started) != launchRetryLimit+1 {
		t.Fatalf("controller starts = %d, want initial plus %d attempts", len(launcher.started), launchRetryLimit)
	}
}

// A failure that cannot succeed on a retry closes the episode outright, even
// with budget left: the payload reads done, and the sweep never re-arms it
// with useless resumes (review on #440).
func TestAutoRestartGiveUpOnNonRetryableDoesNotReArm(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	stub := &resumeStub{st: st, id: rec.ID, fail: func(n int) error {
		return errors.New("codex: unknown model gpt-nope") // terminal on the very first attempt
	}}
	m.launchRetryResume = stub.resumeForLaunchRetry

	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	drainDeferred(deferred)
	gaveUp := st.sessions[rec.ID]
	if state := gaveUp.ProvisionAttempts; state == nil || !state.Done || state.NextRetryAt != nil {
		t.Fatalf("attempt state after a non-retryable failure = %+v, want closed (done) without a countdown", state)
	}
	if stub.started != 1 {
		t.Fatalf("auto restarts = %d, want exactly one attempt before the give-up", stub.started)
	}
	for range 5 {
		if err := m.AutoRestartLaunches(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(*deferred) != 0 {
		t.Fatalf("sweeps after a give-up scheduled %d attempts, want none", len(*deferred))
	}
}

// A dropped attempt (the agent turned out to be alive) leaves no re-armable
// state behind: the counter clears, no budget is spent, and no sweep tick
// ratchets the payload on a healthy session.
func TestAutoRestartDropOnAliveAgentClearsAndDoesNotRatchet(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	stub := &resumeStub{st: st, id: rec.ID, fail: func(n int) error {
		// The lifecycle reconciles a live agent out of the exited state; the
		// resume refusal arrives first. Mimic the reconciliation so the row
		// reads the way production leaves it.
		live := st.sessions[rec.ID]
		live.Activity.State = domain.ActivityIdle
		st.sessions[rec.ID] = live
		return ErrAgentNotExited
	}}
	m.launchRetryResume = stub.resumeForLaunchRetry

	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	drainDeferred(deferred)
	if state := st.sessions[rec.ID].ProvisionAttempts; state != nil {
		t.Fatalf("attempt state after a dropped attempt = %+v, want cleared", state)
	}
	for range 5 {
		if err := m.AutoRestartLaunches(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if stub.started != 1 {
		t.Fatalf("auto restarts = %d, want the sweep to stop after the drop", stub.started)
	}
	if st.sessions[rec.ID].ProvisionAttempts != nil {
		t.Fatalf("repeated sweeps left attempt state %+v, want none", st.sessions[rec.ID].ProvisionAttempts)
	}
}

// An attempt the daemon died during re-runs as the SAME attempt, not a new
// one: the budget does not pay twice for one interrupted attempt.
func TestAutoRestartMidFlightReArmRunsSameAttempt(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	st.sessions[rec.ID] = func(r domain.SessionRecord) domain.SessionRecord {
		r.ProvisionAttempts = &domain.SessionProvisionAttempts{
			Attempts: 2, Limit: launchRetryLimit, LastError: errRoutingTimeout.Error(),
		}
		return r
	}(st.sessions[rec.ID])
	stub := &resumeStub{st: st, id: rec.ID}
	m.launchRetryResume = stub.resumeForLaunchRetry

	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	drainDeferred(deferred)
	if stub.started != 1 {
		t.Fatalf("auto restarts = %d, want the interrupted attempt re-run once", stub.started)
	}
	if stub.attempt != 2 {
		t.Fatalf("re-run attempt = %d, want the interrupted attempt 2, not a new one", stub.attempt)
	}
	// The recovery closed the episode: the counter clears entirely.
	if state := st.sessions[rec.ID].ProvisionAttempts; state != nil {
		t.Fatalf("attempt state after the re-run's recovery = %+v, want cleared", state)
	}
}

// The third reserved attempt the daemon interrupted (restart mid-flight or a
// schedule lost during the last backoff) is re-run as the SAME attempt once;
// when it fails again the episode closes instead of arming a fourth (#586).
func TestAutoRestartInterruptedThirdAttemptReRunsOnceThenCloses(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	st.sessions[rec.ID] = func(r domain.SessionRecord) domain.SessionRecord {
		r.ProvisionAttempts = &domain.SessionProvisionAttempts{
			Attempts: launchRetryLimit, Limit: launchRetryLimit, LastError: errRoutingTimeout.Error(),
		}
		return r
	}(st.sessions[rec.ID])
	stub := &resumeStub{st: st, id: rec.ID, fail: func(n int) error {
		return errRoutingTimeout // transient: the re-run third attempt fails again
	}}
	m.launchRetryResume = stub.resumeForLaunchRetry

	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	drainDeferred(deferred)
	if stub.started != 1 {
		t.Fatalf("auto restarts = %d, want the interrupted third attempt re-run once", stub.started)
	}
	if stub.attempt != launchRetryLimit {
		t.Fatalf("re-run attempt = %d, want the same third attempt, not a fourth", stub.attempt)
	}
	final := st.sessions[rec.ID]
	if state := final.ProvisionAttempts; state == nil || !state.Done || state.NextRetryAt != nil {
		t.Fatalf("attempt state after the third attempt failed = %+v, want closed (done) without a countdown", state)
	}
	for range 3 {
		if err := m.AutoRestartLaunches(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(*deferred) != 0 {
		t.Fatalf("sweeps after the closed episode scheduled %d attempts, want none", len(*deferred))
	}
}

// A configuration failure cannot succeed on a retry: no attempt is scheduled,
// the failed card shows immediately.
func TestSpawnAsyncChatConfigLaunchFailureDoesNotRetry(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{startErr: errors.New("codex: unknown model gpt-nope for account")}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)

	rec, _, _, err := m.Spawn(context.Background(), asyncChatSpawnConfig("do the thing"))
	if err != nil {
		t.Fatal(err)
	}
	(*deferred)[0]()
	final := st.sessions[rec.ID]
	if final.ProvisionState != domain.SessionProvisionFailed {
		t.Fatalf("provision state = %q, want failed", final.ProvisionState)
	}
	if final.ProvisionAttempts != nil {
		t.Fatalf("attempt state = %+v, want none for a configuration failure", final.ProvisionAttempts)
	}
	if len(launcher.started) != 1 {
		t.Fatalf("controller starts = %d, want exactly the failed attempt", len(launcher.started))
	}
}

// workspaceFailureIsNotRetried pins the stage filter: a workspace failure is
// a deterministic local fact, not a provider outage, so no retry is armed.
func TestSpawnAsyncChatWorkspaceFailureDoesNotRetry(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)
	ws := m.workspace.(*fakeWorkspace)
	ws.createErr = errors.New("branch already checked out")

	rec, _, _, err := m.Spawn(context.Background(), asyncChatSpawnConfig("do the thing"))
	if err != nil {
		t.Fatal(err)
	}
	(*deferred)[0]()
	final := st.sessions[rec.ID]
	if final.ProvisionState != domain.SessionProvisionFailed || final.ProvisionAttempts != nil {
		t.Fatalf("workspace failure left %+v, want failed with no attempt state", final)
	}
}

// resumeStub replaces the supervisor's resume call, so the post-exit state
// machine is tested without the full chat resume machinery (which its own
// tests already cover). resume simulates the real resume's durable outcome:
// on success the agent is live again, so the row leaves the exited state.
type resumeStub struct {
	st      *fakeStore
	id      domain.SessionID
	started int
	attempt int
	fail    func(n int) error
}

func (r *resumeStub) resumeForLaunchRetry(_ context.Context, id domain.SessionID, attempt int) (RestoreResult, error) {
	r.started++
	r.attempt = attempt
	if r.fail != nil {
		if err := r.fail(r.started); err != nil {
			return RestoreResult{}, err
		}
	}
	rec := r.st.sessions[id]
	rec.Activity.State = domain.ActivityIdle
	r.st.sessions[id] = rec
	return RestoreResult{Session: rec}, nil
}

// seededExitedSession installs a worker whose agent exited on its own —
// provision ready, no deliberate release — the shape the #439 flap leaves.
func seededExitedSession(t *testing.T, st *fakeStore) domain.SessionRecord {
	t.Helper()
	rec := domain.SessionRecord{
		ID:      domain.SessionID("flap-1"),
		Kind:    domain.KindWorker,
		Harness: domain.HarnessCodex,
		Mode:    domain.SessionModeChat,
		Activity: domain.Activity{
			State:          domain.ActivityExited,
			LastActivityAt: time.Now(),
		},
		ProvisionState: domain.SessionProvisionReady,
		Metadata: domain.SessionMetadata{
			WorkspacePath:          "/work/flap",
			Branch:                 "ao/flap-1/root",
			ProviderConversationID: "thread-flap",
		},
	}
	st.sessions[rec.ID] = rec
	return rec
}

// drainDeferred runs every queued background function the manager produced.
func drainDeferred(deferred *[]func()) {
	for len(*deferred) > 0 {
		(*deferred)[0]()
		*deferred = (*deferred)[1:]
	}
}

// The flap cycle: an agent that died on its own restarts automatically; a
// repeat death consumes the next attempt; the budget eventually runs out and
// the session is left exited with the final state and Resume (#439).
func TestAutoRestartFlappingAgentExhaustsThenStops(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	stub := &resumeStub{st: st, id: rec.ID, fail: func(n int) error {
		if n < launchRetryLimit {
			return errRoutingTimeout // transient: dies again at first turn
		}
		return errors.New("codex: unknown model gpt-nope") // terminal on the last try
	}}
	m.launchRetryResume = stub.resumeForLaunchRetry

	for range launchRetryLimit {
		if err := m.AutoRestartLaunches(context.Background()); err != nil {
			t.Fatal(err)
		}
		drainDeferred(deferred)
	}
	if stub.started != launchRetryLimit {
		t.Fatalf("auto restarts = %d, want the full budget", stub.started)
	}
	final := st.sessions[rec.ID]
	if final.Activity.State != domain.ActivityExited {
		t.Fatalf("activity = %q, want exited after the budget ran out", final.Activity.State)
	}
	if state := final.ProvisionAttempts; state == nil || state.Attempts != launchRetryLimit || state.NextRetryAt != nil {
		t.Fatalf("attempt state = %+v, want exhausted without a countdown", state)
	}
	// The exhausted episode must not re-arm: sweeping again starts nothing.
	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*deferred) != 0 {
		t.Fatalf("sweep after exhaustion scheduled %d attempts, want none", len(*deferred))
	}
}

// A recovered auto restart clears the episode, and the sweep neither restarts
// a live-again session nor one whose terminal AO released on purpose.
func TestAutoRestartRecoversAndSweepRespectsEligibility(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	stub := &resumeStub{st: st, id: rec.ID, fail: func(n int) error {
		if n == 1 {
			return errRoutingTimeout
		}
		return nil
	}}
	m.launchRetryResume = stub.resumeForLaunchRetry

	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	drainDeferred(deferred)
	if stub.started != 2 {
		t.Fatalf("auto restarts = %d, want the failed attempt plus the recovery", stub.started)
	}
	if state := st.sessions[rec.ID].ProvisionAttempts; state != nil {
		t.Fatalf("attempt state after recovery = %+v, want cleared", state)
	}
	// A live-again session is not a candidate.
	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*deferred) != 0 {
		t.Fatalf("sweep of a recovered session scheduled %d attempts, want none", len(*deferred))
	}

	// A later independent exit gets a fresh budget after genuine recovery.
	rec = st.sessions[rec.ID]
	rec.Activity.State = domain.ActivityExited
	rec.Activity.LastActivityAt = m.clock()
	st.sessions[rec.ID] = rec
	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	drainDeferred(deferred)
	if stub.started != 3 || stub.attempt != 1 {
		t.Fatalf("later exit: resumes=%d, attempt=%d, want third resume at attempt 1", stub.started, stub.attempt)
	}

	// A deliberately released terminal (AO stopped it on purpose) is not one
	// either: runtime_released_launch_id must name the CURRENT launch.
	rec = st.sessions[rec.ID]
	rec.Activity.State = domain.ActivityExited
	rec.Metadata.RuntimeLaunchID = "launch-2"
	rec.Metadata.RuntimeReleasedLaunchID = "launch-2"
	st.sessions[rec.ID] = rec
	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*deferred) != 0 {
		t.Fatalf("sweep of a released launch scheduled %d attempts, want none", len(*deferred))
	}
}

// A session the user parked exited long ago must not come back to life when
// the supervisor's sweep first sees it (fresh daemon boot, mass upgrade):
// only fresh exits arm a fresh episode.
func TestAutoRestartSkipsParkedExitedSessions(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	m.browserCapabilities = browsersvc.NewAuthority()
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	rec.Activity.LastActivityAt = time.Now().Add(-2 * launchRestartWindow)
	st.sessions[rec.ID] = rec
	stub := &resumeStub{st: st, id: rec.ID}
	m.launchRetryResume = stub.resumeForLaunchRetry

	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*deferred) != 0 {
		t.Fatalf("sweep armed %d attempts for a parked session, want none", len(*deferred))
	}
	if st.sessions[rec.ID].ProvisionAttempts != nil {
		t.Fatalf("parked session grew attempt state %+v, want none", st.sessions[rec.ID].ProvisionAttempts)
	}
}

// launchFailureRetryable sorts the provider-shaped failures: timeouts and
// connection failures retry, configuration does not.
func TestLaunchFailureRetryableClassification(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"routing timeout", errRoutingTimeout, true},
		{"deadline", context.DeadlineExceeded, true},
		{"connection refused", errors.New("dial tcp 127.0.0.1:443: connection refused"), true},
		{"connection reset", errors.New("read: connection reset by peer"), true},
		{"canceled stop", context.Canceled, false},
		{"unknown model", errors.New("codex: unknown model gpt-nope"), false},
		{"binary missing", ports.ErrAgentBinaryNotFound, false},
		{"chat unsupported", ports.ErrChatUnsupported, false},
		{"not logged in", errors.New("codex: Not logged in"), false},
		{"unauthorized", errors.New("401 unauthorized from provider"), false},
	}
	for _, tc := range cases {
		if got := launchFailureRetryable(tc.err); got != tc.want {
			t.Fatalf("%s: retryable = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A manual resume drops the episode: the counter clears and the next failure
// starts a fresh budget.
func TestManualResumeClearsLaunchRetryEpisode(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	rec := seededExitedSession(t, st)
	st.sessions[rec.ID] = func(r domain.SessionRecord) domain.SessionRecord {
		r.ProvisionAttempts = &domain.SessionProvisionAttempts{Attempts: launchRetryLimit, Limit: launchRetryLimit, LastError: errRoutingTimeout.Error()}
		return r
	}(st.sessions[rec.ID])

	m.clearLaunchRetry(context.Background(), rec.ID)
	if state := st.sessions[rec.ID].ProvisionAttempts; state != nil {
		t.Fatalf("attempt state after manual resume = %+v, want cleared", state)
	}
}

func TestAutoRestartImmediateExitAfterSuccessfulResume(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, _ := newChatManager(t, &recordingLauncher{})
	deferred := deferredBackground(m)
	now := time.Unix(1700000000, 0).UTC()
	m.clock = func() time.Time { return now }
	rec := seededExitedSession(t, st)
	rec.Activity.LastActivityAt = now
	st.sessions[rec.ID] = rec
	stub := &resumeStub{st: st, id: rec.ID}
	m.launchRetryResume = func(ctx context.Context, id domain.SessionID, attempt int) (RestoreResult, error) {
		result, err := stub.resumeForLaunchRetry(ctx, id, attempt)
		if err != nil {
			return result, err
		}
		// The controller reached idle, then exited before Resume's final record read.
		result.Session.Metadata.ControllerGeneration = fmt.Sprintf("generation-%d", stub.started)
		result.Session.Activity.State = domain.ActivityExited
		result.Session.Activity.LastActivityAt = now
		st.sessions[id] = result.Session
		return result, nil
	}
	for want := 1; want <= launchRetryLimit; want++ {
		if err := m.AutoRestartLaunches(context.Background()); err != nil {
			t.Fatal(err)
		}
		state := st.sessions[rec.ID].ProvisionAttempts
		if len(*deferred) != 1 || state == nil || state.Attempts != want || state.NextRetryAt == nil {
			t.Fatalf("want one scheduled attempt %d, queued=%d state=%+v", want, len(*deferred), state)
		}
		run := (*deferred)[0]
		*deferred = (*deferred)[1:]
		run()
		if stub.started != want || stub.attempt != want {
			t.Fatalf("resume calls=%d, attempt=%d, want %d", stub.started, stub.attempt, want)
		}
	}
	for range 3 {
		if err := m.AutoRestartLaunches(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	state := st.sessions[rec.ID].ProvisionAttempts
	if len(*deferred) != 0 || state == nil || !state.Done || state.Attempts != launchRetryLimit || state.NextRetryAt != nil {
		t.Fatalf("want exhausted episode, queued=%d state=%+v", len(*deferred), state)
	}
}

// Apply the synthetic exit on the first read after its deadline. The
// fake store has no synchronization for a concurrent timer callback.
type delayedExitStore struct {
	*fakeStore
	exitAt time.Time
}

func (s *delayedExitStore) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	if !s.exitAt.IsZero() && !time.Now().Before(s.exitAt) {
		current := s.sessions[id]
		current.Activity.State = domain.ActivityExited
		current.Activity.LastActivityAt = s.exitAt
		s.sessions[id] = current
		s.exitAt = time.Time{}
	}
	return s.fakeStore.GetSession(ctx, id)
}

func TestAutoRestartExitAfterIdleSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _ := newChatManager(t, &recordingLauncher{})
		delayed := &delayedExitStore{fakeStore: st}
		m.store = delayed
		queue := deferredBackground(m)
		rec := seededExitedSession(t, st)
		stub := &resumeStub{st: st, id: rec.ID}
		m.launchRetryResume = func(ctx context.Context, id domain.SessionID, attempt int) (RestoreResult, error) {
			result, err := stub.resumeForLaunchRetry(ctx, id, attempt)
			result.Session.Metadata.ControllerGeneration = fmt.Sprintf("generation-%d", stub.started)
			st.sessions[id] = result.Session
			// Resume returned idle. The same controller exits before the next sweep.
			delayed.exitAt = m.clock().Add(250 * time.Millisecond)
			return result, err
		}
		for want := 1; want <= launchRetryLimit; want++ {
			if err := m.AutoRestartLaunches(t.Context()); err != nil {
				t.Fatal(err)
			}
			if len(*queue) != 1 {
				t.Fatalf("queued=%d, want one", len(*queue))
			}
			run := (*queue)[0]
			*queue = (*queue)[1:]
			run()
			time.Sleep(500 * time.Millisecond)
			if _, _, err := delayed.GetSession(t.Context(), rec.ID); err != nil {
				t.Fatal(err)
			}
			if stub.started != want || stub.attempt != want {
				t.Fatalf("resume #%d used attempt %d", stub.started, stub.attempt)
			}
		}
		if err := m.AutoRestartLaunches(t.Context()); err != nil {
			t.Fatal(err)
		}
		state := st.sessions[rec.ID].ProvisionAttempts
		if len(*queue) != 0 || state == nil || !state.Done || state.Attempts != launchRetryLimit || state.NextRetryAt != nil {
			t.Fatalf("queued=%d state=%+v", len(*queue), state)
		}
	})
}

func TestAutoRestartStableRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _ := newChatManager(t, &recordingLauncher{})
		queue := deferredBackground(m)
		rec := seededExitedSession(t, st)
		stub := &resumeStub{st: st, id: rec.ID}
		m.launchRetryResume = stub.resumeForLaunchRetry
		start := m.clock()
		if err := m.AutoRestartLaunches(t.Context()); err != nil {
			t.Fatal(err)
		}
		drainDeferred(queue)
		if elapsed := m.clock().Sub(start); elapsed != 4*time.Second || st.sessions[rec.ID].ProvisionAttempts != nil {
			t.Fatalf("recovery after %v, want 2s backoff plus 2s stable", elapsed)
		}
		current := st.sessions[rec.ID]
		current.Activity.State = domain.ActivityExited
		current.Activity.LastActivityAt = m.clock()
		st.sessions[rec.ID] = current
		if err := m.AutoRestartLaunches(t.Context()); err != nil {
			t.Fatal(err)
		}
		drainDeferred(queue)
		if stub.started != 2 || stub.attempt != 1 {
			t.Fatalf("resumes=%d attempt=%d", stub.started, stub.attempt)
		}
	})
}

func TestAutoRestartManualResumeInvalidatesOldCountdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _ := newChatManager(t, &recordingLauncher{})
		queue := deferredBackground(m)
		rec := seededExitedSession(t, st)
		starts := 0
		m.launchRetryResume = func(_ context.Context, id domain.SessionID, attempt int) (RestoreResult, error) {
			starts++
			if attempt != starts {
				t.Fatalf("resume %d used attempt %d", starts, attempt)
			}
			current := st.sessions[id]
			current.Metadata.ControllerGeneration = fmt.Sprintf("exit-%d", starts)
			current.Activity.LastActivityAt = m.clock()
			st.sessions[id] = current
			return RestoreResult{Session: current}, nil
		}

		// A manual resume clears the episode during backoff. Its worker
		// exits too, and the next sweep reserves a fresh attempt one.
		if err := m.AutoRestartLaunches(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := m.clearLaunchRetry(t.Context(), rec.ID); err != nil {
			t.Fatal(err)
		}
		rec.Metadata.ControllerGeneration = "manual"
		st.sessions[rec.ID] = rec
		if err := m.AutoRestartLaunches(t.Context()); err != nil {
			t.Fatal(err)
		}
		if len(*queue) != 2 {
			t.Fatalf("queued=%d, want old and new countdowns", len(*queue))
		}
		old := (*queue)[0]
		*queue = (*queue)[1:]
		old()
		time.Sleep(launchRetryBackoff[0])
		if err := m.AutoRestartLaunches(t.Context()); err != nil {
			t.Fatal(err)
		}
		if starts != 0 || len(*queue) != 1 {
			t.Fatalf("obsolete countdown: starts=%d queued=%d, want 0 and 1", starts, len(*queue))
		}
		drainDeferred(queue)
		state := st.sessions[rec.ID].ProvisionAttempts
		if starts != launchRetryLimit || state == nil || !state.Done || state.Attempts != launchRetryLimit {
			t.Fatalf("starts=%d state=%+v, want one exhausted episode", starts, state)
		}
	})
}

type blockingRetryWriteStore struct {
	*fakeStore
	entered chan struct{}
	release chan struct{}
}

func (s *blockingRetryWriteStore) SetSessionProvisionAttemptsUnlessArchived(ctx context.Context, id domain.SessionID, attempts *domain.SessionProvisionAttempts, now time.Time) (bool, error) {
	if attempts != nil && attempts.NextRetryAt != nil {
		close(s.entered)
		<-s.release
	}
	return s.fakeStore.SetSessionProvisionAttemptsUnlessArchived(ctx, id, attempts, now)
}

func TestAutoRestartManualClearSerializesClaimWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m, st, _ := newChatManager(t, &recordingLauncher{})
		queue := deferredBackground(m)
		rec := seededExitedSession(t, st)
		blocked := &blockingRetryWriteStore{fakeStore: st, entered: make(chan struct{}), release: make(chan struct{})}
		m.store = blocked
		claim := m.claimLaunchAttempt(rec.ID, 1)
		if claim == nil {
			t.Fatal("missing initial claim")
		}
		queued := make(chan struct{})
		go func() {
			m.queueLaunchAttempt(claim, rec, 1, "")
			close(queued)
		}()
		<-blocked.entered

		// If the old writer did not hold the claim lock, deliberately let
		// manual clear finish before its delayed write. Otherwise the two
		// operations must linearize with the write first and clear second.
		unlocked := m.launchRetryMu.TryLock()
		if unlocked {
			m.launchRetryMu.Unlock()
		}
		cleared := make(chan error, 1)
		go func() { cleared <- m.clearLaunchRetry(t.Context(), rec.ID) }()
		var clearErr error
		if unlocked {
			clearErr = <-cleared
		}
		close(blocked.release)
		<-queued
		if !unlocked {
			clearErr = <-cleared
		}
		if clearErr != nil {
			t.Fatal(clearErr)
		}
		if unlocked || st.sessions[rec.ID].ProvisionAttempts != nil || m.ownsLaunchAttempt(claim) {
			t.Fatalf("obsolete write survived manual clear: unlocked=%v state=%+v", unlocked, st.sessions[rec.ID].ProvisionAttempts)
		}
		m.launchRetryResume = func(context.Context, domain.SessionID, int) (RestoreResult, error) {
			t.Fatal("obsolete callback started after manual clear")
			return RestoreResult{}, nil
		}
		drainDeferred(queue)
	})
}

func TestLaunchRetryAdmissionRejectsObsoleteClaim(t *testing.T) {
	m, st, _ := newChatManager(t, &recordingLauncher{})
	rec := seededExitedSession(t, st)
	claim := m.claimLaunchAttempt(rec.ID, 1)
	if claim == nil {
		t.Fatal("missing initial claim")
	}
	if err := m.clearLaunchRetry(t.Context(), rec.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := m.resumeAgentWithOperationClaim(t.Context(), rec.ID, false, "launch retry", false, claim); !errors.Is(err, context.Canceled) {
		t.Fatalf("obsolete automatic admission: %v, want canceled", err)
	}
}

func TestLaunchRetryOnlyClearsOwnedInterruptedGeneration(t *testing.T) {
	m, st, _ := newChatManager(t, &recordingLauncher{})
	m.dataDir = t.TempDir()
	rec := seededExitedSession(t, st)
	rec.Mode = domain.SessionModeTUI
	rec.CreatedAt = m.clock()
	rec.Activity.LastActivityAt = m.clock()
	rec.Metadata.AgentSessionID = "native-thread"
	note := func(launch string) domain.SessionRecord {
		r := rec
		r.Activity.State = domain.ActivityActive
		r.Metadata.RuntimeLaunchID = launch
		r.Metadata.RuntimeReleasedLaunchID = ""
		if err := m.noteInterruptedTerminalRecovery(r); err != nil {
			t.Fatal(err)
		}
		r.Activity.State = domain.ActivityExited
		r.Metadata.RuntimeReleasedLaunchID = launch
		if !m.interruptedRecoveryIntentMatches(r) {
			t.Fatal("fixture did not create an exact recovery marker")
		}
		return r
	}
	first := note("old-generation")
	old := m.claimLaunchAttempt(rec.ID, 1)
	if old == nil {
		t.Fatal("missing initial claim")
	}
	if err := m.clearLaunchRetry(t.Context(), rec.ID); err != nil {
		t.Fatal(err)
	}
	if err := m.clearInterruptedRecovery(rec.ID); err != nil {
		t.Fatal(err)
	}
	newer := note("new-generation")
	claim := m.claimLaunchAttempt(rec.ID, 1)
	if claim == nil {
		t.Fatal("missing replacement claim")
	}
	if err := m.clearInterruptedRecoveryForClaim(old, first); err != nil {
		t.Fatal(err)
	}
	if err := m.clearInterruptedRecoveryForClaim(claim, first); err != nil {
		t.Fatal(err)
	}
	if !m.interruptedRecoveryIntentMatches(newer) {
		t.Fatal("obsolete recovery removed the replacement marker")
	}
	if err := m.clearInterruptedRecoveryForClaim(claim, newer); err != nil {
		t.Fatal(err)
	}
	if m.interruptedRecoveryIntentMatches(newer) {
		t.Fatal("owned recovery did not clear its exact marker")
	}
}

func TestCodexPreHandshakeEpisode(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, _ := newChatManager(t, &recordingLauncher{})
	rec := seededExitedSession(t, st)
	rec.Mode = domain.SessionModeTUI
	rec.Metadata.RuntimeLaunchID = "launch-0"
	rec.Metadata.AgentSessionID = ""
	st.sessions[rec.ID] = rec
	starts := 0
	for i := 0; i < 6; i++ {
		// Reconstruct scheduler state across daemon restarts. Only the durable
		// reservation survives, not the in-memory claim.
		if i > 0 {
			m, _, _ = newChatManager(t, &recordingLauncher{})
			m.store = st
		}
		queue := deferredBackground(m)
		m.launchRetryResume = func(_ context.Context, id domain.SessionID, attempt int) (RestoreResult, error) {
			starts++
			if attempt != starts {
				t.Fatalf("resume %d used attempt %d", starts, attempt)
			}
			current := st.sessions[id]
			current.Metadata.RuntimeLaunchID = fmt.Sprintf("launch-%d", starts)
			current.Metadata.CodexActivityFacts = fmt.Sprintf(`{"launchId":%q,"exitCode":23}`, current.Metadata.RuntimeLaunchID)
			current.Activity.LastActivityAt = m.clock()
			st.sessions[id] = current
			return RestoreResult{Session: current}, nil
		}
		if i > 0 {
			m.considerLaunchRetry(rec) // delayed original generation
		}
		for range 2 {
			if err := m.AutoRestartLaunches(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		drainDeferred(queue)
		if starts != min(i+1, launchRetryLimit) {
			t.Fatalf("sweep %d: starts=%d state=%+v", i, starts, st.sessions[rec.ID].ProvisionAttempts)
		}
	}
	state := st.sessions[rec.ID].ProvisionAttempts
	if state == nil || !state.Done || state.Attempts != launchRetryLimit || state.SourceLaunchID != "launch-3" ||
		!strings.Contains(state.LastError, "exit code 23") || !strings.Contains(state.LastError, "launch-3") {
		t.Fatalf("final state = %+v", state)
	}
}

func TestCodexRetryRecoveryAndManualStop(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, _ := newChatManager(t, &recordingLauncher{})
	queue := deferredBackground(m)
	rec := seededExitedSession(t, st)
	rec.Mode = domain.SessionModeTUI
	rec.Metadata.RuntimeLaunchID = "launch-current"
	rec.Metadata.AgentSessionID = "native-thread"
	rec.Metadata.AgentSessionIDLaunchID = rec.Metadata.RuntimeLaunchID
	rec.ProvisionAttempts = &domain.SessionProvisionAttempts{SourceLaunchID: "previous", Attempts: 3, Limit: 3}
	st.sessions[rec.ID] = rec
	m.considerLaunchRetry(rec)
	current := st.sessions[rec.ID]
	if a := current.ProvisionAttempts; a == nil || a.Attempts != 1 || a.Done || a.SourceLaunchID != "" {
		t.Fatalf("acknowledged generation did not earn fresh budget: %+v", a)
	}
	current.Metadata.RuntimeReleasedLaunchID = current.Metadata.RuntimeLaunchID
	st.sessions[rec.ID] = current
	m.launchRetryResume = func(context.Context, domain.SessionID, int) (RestoreResult, error) {
		t.Fatal("manual stop relaunched")
		return RestoreResult{}, nil
	}
	drainDeferred(queue)
	if err := m.AutoRestartLaunches(t.Context()); err != nil {
		t.Fatal(err)
	}
	drainDeferred(queue)
}

func TestCodexRetryDoesNotTreatMissingGenerationAsAcknowledged(t *testing.T) {
	m, st, _ := newChatManager(t, &recordingLauncher{})
	queue := deferredBackground(m)
	rec := seededExitedSession(t, st)
	rec.Mode = domain.SessionModeTUI
	rec.ProvisionAttempts = &domain.SessionProvisionAttempts{SourceLaunchID: "previous", Attempts: 3, Limit: 3}
	st.sessions[rec.ID] = rec
	if m.dueLaunchAttempt(rec) != 0 {
		t.Fatal("unknown generation must not earn a new budget")
	}
	m.considerLaunchRetry(rec)
	if st.sessions[rec.ID].ProvisionAttempts.Attempts != 3 || len(*queue) != 0 {
		t.Fatal("unknown generation restarted managed work")
	}
}

type delayedCodexExitStore struct {
	*fakeStore
	updated bool
}

func (s *delayedCodexExitStore) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	rec, ok, err := s.fakeStore.GetSession(ctx, id)
	if ok && !s.updated {
		s.updated = true
		current := rec
		current.Metadata.CodexActivityFacts = fmt.Sprintf(`{"launchId":%q,"exitCode":23}`, current.Metadata.RuntimeLaunchID)
		s.sessions[id] = current
	}
	return rec, ok, err
}

func TestCodexRetryUsesLatestExitCode(t *testing.T) {
	m, st, _ := newChatManager(t, &recordingLauncher{})
	rec := seededExitedSession(t, st)
	rec.Mode = domain.SessionModeTUI
	rec.Metadata.RuntimeLaunchID = "launch-current"
	rec.ProvisionAttempts = &domain.SessionProvisionAttempts{SourceLaunchID: "previous", Attempts: 3, Limit: 3}
	st.sessions[rec.ID] = rec
	m.store = &delayedCodexExitStore{fakeStore: st}
	queue := deferredBackground(m)
	for range 2 {
		if err := m.AutoRestartLaunches(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	state := st.sessions[rec.ID].ProvisionAttempts
	if state == nil || !state.Done || state.Attempts != 3 || state.SourceLaunchID != "launch-current" ||
		!strings.Contains(state.LastError, "exit code 23") || len(*queue) != 0 {
		t.Fatalf("final state = %+v, queued = %d", state, len(*queue))
	}
}

func TestLaunchRetryRejectsOldSourceBeforeDurableWrite(t *testing.T) {
	m, st, _ := newChatManager(t, &recordingLauncher{})
	queue := deferredBackground(m)
	old := seededExitedSession(t, st)
	old.Mode = domain.SessionModeTUI
	old.Metadata.RuntimeLaunchID = "launch-old"
	old.ProvisionAttempts = &domain.SessionProvisionAttempts{SourceLaunchID: "launch-old", Attempts: 3, Limit: 3}
	newer := old
	newer.Metadata.RuntimeLaunchID = "launch-new"
	newer.ProvisionAttempts = &domain.SessionProvisionAttempts{SourceLaunchID: "launch-new", Attempts: 1, Limit: 3}
	st.sessions[old.ID] = newer
	m.scheduleLaunchAttemptObserved(old, 3, "old exhausted callback")
	m.scheduleLaunchAttemptObserved(old, 1, "old scheduled callback")
	got := st.sessions[old.ID].ProvisionAttempts
	if got == nil || got.Attempts != 1 || got.SourceLaunchID != "launch-new" || got.Done || len(*queue) != 0 {
		t.Fatalf("stale source changed new budget: %+v queue=%d", got, len(*queue))
	}
}

type passiveCodexRetryAgent struct {
	supervisedLaunchAgent
	launchPrompt string
	launches     int
	restores     int
	afterStart   bool
}

func (a *passiveCodexRetryAgent) GetRestoreCommand(context.Context, ports.RestoreConfig) ([]string, bool, error) {
	a.restores++
	return []string{"codex", "resume"}, true, nil
}

func (a *passiveCodexRetryAgent) GetLaunchCommand(_ context.Context, cfg ports.LaunchConfig) ([]string, error) {
	a.launches++
	a.launchPrompt = cfg.Prompt
	return []string{"codex", cfg.Prompt}, nil
}

func (a *passiveCodexRetryAgent) GetPromptDeliveryStrategy(context.Context, ports.LaunchConfig) (ports.PromptDeliveryStrategy, error) {
	if a.afterStart {
		return ports.PromptDeliveryAfterStart, nil
	}
	return ports.PromptDeliveryInCommand, nil
}

func TestCodexPreHandshakeRetryNeverReplaysPrompt(t *testing.T) {
	for _, afterStart := range []bool{false, true} {
		t.Run(fmt.Sprint(afterStart), func(t *testing.T) {
			rt := &fakeRestartRuntime{fakeRuntime: &fakeRuntime{aliveByHandle: map[string]bool{"tmux-mer-1": true}}}
			agent := &passiveCodexRetryAgent{afterStart: afterStart}
			messenger := &fakeMessenger{}
			m, st, _ := newExitedResumeManagerWithMessenger(t, rt, agent, messenger)
			rec := st.sessions["mer-1"]
			rec.Mode = domain.SessionModeTUI
			rec.Metadata.AgentSessionID = ""
			rec.ProvisionState = domain.SessionProvisionReady
			rec.ProvisionAttempts = &domain.SessionProvisionAttempts{SourceLaunchID: rec.Metadata.RuntimeLaunchID, Attempts: 1, Limit: 3}
			st.sessions[rec.ID] = rec
			claim := m.claimLaunchAttempt(rec.ID, 1)
			if claim == nil {
				t.Fatal("missing retry claim")
			}
			defer m.releaseLaunchAttempt(claim)
			result, err := m.resumeWithLaunchRetry(t.Context(), claim, 1, false)
			if err != nil {
				t.Fatal(err)
			}
			if result.Mode != RestoreModeFresh || rt.restarted != 1 || agent.restores != 0 || agent.launches != 1 || agent.launchPrompt != "" ||
				slices.Contains(rt.lastCfg.Argv, rec.Metadata.Prompt) || len(messenger.msgs) != 0 ||
				st.sessions[rec.ID].Metadata.Prompt != rec.Metadata.Prompt {
				t.Fatalf("unexpected prompt replay or native claim: mode=%s restarts=%d restores=%d launchPrompt=%q messages=%v", result.Mode, rt.restarted, agent.restores, agent.launchPrompt, messenger.msgs)
			}
		})
	}
}

// Acknowledgement is evidence of an already delivered turn, not proof that
// the stored native identity belongs to this launch. Never restore stale IDs
// or reconstruct the original prompt when automatic history is uncertain.
type acknowledgedCodexRetryAgent struct {
	passiveCodexRetryAgent
	historyAvailable bool
	restoreAvailable bool
	historyID        string
	restoreID        string
}

func (a *acknowledgedCodexRetryAgent) NativeConversationExists(_ context.Context, _ ports.SessionRef, id string, _ map[string]string) (bool, error) {
	a.historyID = id
	return a.historyAvailable, nil
}

func (a *acknowledgedCodexRetryAgent) GetRestoreCommand(_ context.Context, cfg ports.RestoreConfig) ([]string, bool, error) {
	a.restores++
	a.restoreID = cfg.Session.Metadata[ports.MetadataKeyAgentSessionID]
	return []string{"codex", "resume", a.restoreID}, a.restoreAvailable, nil
}

func TestCodexAcknowledgedRetryRequiresExactNativeHistory(t *testing.T) {
	for _, tc := range []struct {
		name, id, generation         string
		history, restore, wantNative bool
	}{
		{name: "missing identity"},
		{name: "stale identity", id: "agent-old", generation: "other-launch"},
		{name: "missing history", id: "agent-current", generation: "launch-old"},
		{name: "adapter refuses", id: "agent-current", generation: "launch-old", history: true},
		{name: "current history", id: "agent-current", generation: "launch-old", history: true, restore: true, wantNative: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRestartRuntime{fakeRuntime: &fakeRuntime{aliveByHandle: map[string]bool{"tmux-mer-1": true}}}
			agent := &acknowledgedCodexRetryAgent{historyAvailable: tc.history, restoreAvailable: tc.restore}
			messenger := &fakeMessenger{}
			m, st, _ := newExitedResumeManagerWithMessenger(t, rt, agent, messenger)
			rec := st.sessions["mer-1"]
			rec.Mode = domain.SessionModeTUI
			rec.Metadata.AgentSessionID, rec.Metadata.AgentSessionIDLaunchID = tc.id, tc.generation
			rec.Metadata.CodexActivityFacts = fmt.Sprintf(`{"launchId":%q,"promptAcknowledged":true}`, rec.Metadata.RuntimeLaunchID)
			rec.ProvisionState = domain.SessionProvisionReady
			rec.ProvisionAttempts = &domain.SessionProvisionAttempts{Attempts: 1, Limit: launchRetryLimit}
			st.sessions[rec.ID] = rec
			claim := m.claimLaunchAttempt(rec.ID, 1)
			if claim == nil {
				t.Fatal("missing retry claim")
			}
			defer m.releaseLaunchAttempt(claim)
			result, err := m.resumeWithLaunchRetry(t.Context(), claim, 1, false)
			if tc.wantNative {
				if err != nil || result.Mode != RestoreModeNative || rt.restarted != 1 || agent.restores != 1 || agent.historyID != tc.id || agent.restoreID != tc.id ||
					!slices.Contains(rt.lastCfg.Argv, tc.id) || slices.Contains(rt.lastCfg.Argv, rec.Metadata.Prompt) {
					t.Fatalf("current native retry: result=%+v err=%v restarts=%d", result, err, rt.restarted)
				}
			} else {
				if !errors.Is(err, errCodexRetryNativeUnavailable) || rt.restarted != 0 {
					t.Fatalf("uncertain native retry: err=%v restarts=%d", err, rt.restarted)
				}
				if tc.id == "" || tc.generation != rec.Metadata.RuntimeLaunchID {
					if agent.historyID != "" || agent.restores != 0 {
						t.Fatal("uncertain identity reached the native adapter")
					}
				} else if !tc.history && agent.restores != 0 {
					t.Fatal("missing history reached the native adapter")
				}
			}
			if agent.launches != 0 || agent.launchPrompt != "" || len(messenger.msgs) != 0 ||
				st.sessions[rec.ID].Metadata.Prompt != rec.Metadata.Prompt {
				t.Fatal("automatic retry replayed or erased the saved prompt")
			}
		})
	}
}

func TestCodexAutomaticRetryPolicy(t *testing.T) {
	rec := domain.SessionRecord{Harness: domain.HarnessCodex, Mode: domain.SessionModeTUI}
	rec.Metadata.RuntimeLaunchID = "current"
	for _, tc := range []struct {
		name, operation, launch, nativeID, nativeLaunch, facts string
		history, passive, native, held                         bool
	}{
		{"pending", "launch retry", "current", "", "", "", false, true, false, false},
		{"old facts", "launch retry", "current", "old-id", "old", `{"launchId":"old","promptAcknowledged":true}`, false, true, false, false},
		{"ack without id", "launch retry", "current", "", "", `{"launchId":"current","promptAcknowledged":true}`, false, false, false, true},
		{"ack stale id", "launch retry", "current", "old-id", "old", `{"launchId":"current","promptAcknowledged":true}`, false, false, false, true},
		{"current native", "launch retry", "current", "native-id", "current", "", false, false, true, false},
		{"unknown launch", "launch retry", "", "old-id", "", "", false, false, false, true},
		{"manual unchanged", "resume", "current", "", "", `{"launchId":"current","promptAcknowledged":true}`, false, false, false, false},
		{"startup unchanged", "startup crash recovery", "current", "", "", "", true, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := rec
			row.Metadata.RuntimeLaunchID, row.Metadata.AgentSessionID, row.Metadata.AgentSessionIDLaunchID, row.Metadata.CodexActivityFacts = tc.launch, tc.nativeID, tc.nativeLaunch, tc.facts
			passive, native, err := codexAutomaticRetryPolicy(row, tc.operation, tc.history)
			if passive != tc.passive || native != tc.native || errors.Is(err, errCodexRetryNativeUnavailable) != tc.held {
				t.Fatalf("policy: passive=%v native=%v err=%v", passive, native, err)
			}
			if tc.held && launchFailureRetryable(err) {
				t.Fatal("unproven native history must not consume further attempts")
			}
		})
	}
}

func TestCodexUnprovenNativeRetryClosesWithoutRearming(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, _ := newChatManager(t, &recordingLauncher{})
	queue := deferredBackground(m)
	rec := seededExitedSession(t, st)
	rec.Mode = domain.SessionModeTUI
	rec.Metadata.RuntimeLaunchID = "current"
	rec.Metadata.AgentSessionID = ""
	rec.Metadata.CodexActivityFacts = `{"launchId":"current","promptAcknowledged":true}`
	st.sessions[rec.ID] = rec
	calls := 0
	m.launchRetryResume = func(context.Context, domain.SessionID, int) (RestoreResult, error) {
		calls++
		return RestoreResult{}, errCodexRetryNativeUnavailable
	}
	m.scheduleLaunchAttempt(rec.ID, 0, "")
	drainDeferred(queue)
	if err := m.AutoRestartLaunches(t.Context()); err != nil {
		t.Fatal(err)
	}
	drainDeferred(queue)
	state := st.sessions[rec.ID].ProvisionAttempts
	if calls != 1 || state == nil || !state.Done || state.Attempts != 1 || state.NextRetryAt != nil || state.SourceLaunchID != "current" || state.LastError != errCodexRetryNativeUnavailable.Error() {
		t.Fatalf("unproven native history rearmed or lost the visible reason: calls=%d state=%+v", calls, state)
	}
}

func TestCodexUnprovenNativeRetryCannotCloseReplacementGeneration(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, _ := newChatManager(t, &recordingLauncher{})
	queue := deferredBackground(m)
	rec := seededExitedSession(t, st)
	rec.Mode = domain.SessionModeTUI
	rec.Metadata.RuntimeLaunchID = "current"
	rec.Metadata.AgentSessionID = ""
	rec.Metadata.CodexActivityFacts = `{"launchId":"current","promptAcknowledged":true}`
	st.sessions[rec.ID] = rec
	replacement := &domain.SessionProvisionAttempts{SourceLaunchID: "replacement", Attempts: 2, Limit: 3}
	calls := 0
	m.launchRetryResume = func(context.Context, domain.SessionID, int) (RestoreResult, error) {
		calls++
		row := st.sessions[rec.ID]
		row.Metadata.RuntimeLaunchID = "replacement"
		row.ProvisionAttempts = replacement
		st.sessions[rec.ID] = row
		return RestoreResult{}, errCodexRetryNativeUnavailable
	}
	m.scheduleLaunchAttempt(rec.ID, 0, "")
	drainDeferred(queue)
	got := st.sessions[rec.ID]
	if calls != 1 || got.Metadata.RuntimeLaunchID != "replacement" || got.ProvisionAttempts != replacement || got.ProvisionAttempts.Done || got.ProvisionAttempts.LastError != "" {
		t.Fatalf("stale hold changed replacement: calls=%d state=%+v", calls, got.ProvisionAttempts)
	}
}

func TestStaleAsyncFailureCannotMutateReplacementRun(t *testing.T) {
	m, st, _ := newChatManager(t, &recordingLauncher{})
	queue := deferredBackground(m)
	rec := seededExitedSession(t, st)
	rec.Activity.State = domain.ActivityActive
	rec.ProvisionState = domain.SessionProvisionReady
	rec.Metadata.ControllerGeneration = "replacement-controller"
	st.sessions[rec.ID] = rec
	old := &asyncChatSpawnRun{}
	replacement := &asyncChatSpawnRun{}
	m.asyncChatSpawns[rec.ID] = replacement
	m.failAsyncChatSpawn(t.Context(), rec.ID, old, wrapSpawnStage(rec.ID, ErrChatController, context.DeadlineExceeded))
	got := st.sessions[rec.ID]
	if got.ProvisionState != domain.SessionProvisionReady || got.Metadata.ControllerGeneration != "replacement-controller" ||
		got.ProvisionAttempts != nil || len(*queue) != 0 || m.asyncChatSpawns[rec.ID] != replacement {
		t.Fatalf("obsolete async failure mutated replacement run: %+v queue=%d", got, len(*queue))
	}
}
