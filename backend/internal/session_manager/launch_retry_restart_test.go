package sessionmanager

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

// Lose a real persisted countdown, then let a sweep that observed the due
// reservation finish after the replacement worker has spent it (#586, #608).
func TestAutoRestartReservedThirdAttemptAcrossSQLiteRestart(t *testing.T) {
	for _, mode := range []domain.SessionMode{domain.SessionModeChat, domain.SessionModeTUI} {
		t.Run(string(mode), func(t *testing.T) {
			ctx := t.Context()
			launcher := &healthCheckLauncher{err: ports.ErrChatHostNotRunning}
			dir := t.TempDir()
			now := time.Unix(1700000000, 0).UTC()
			newManager := func(st *sqlite.Store) *Manager {
				return New(Deps{
					Chat: launcher, Store: st, Lifecycle: lifecycle.New(st, nil),
					Runtime: &fakeRuntime{}, Agents: fakeAgents{},
					Workspace: &fakeWorkspace{}, Messenger: &fakeMessenger{}, DataDir: dir, Clock: func() time.Time { return now },
				})
			}
			const id domain.SessionID = "mer-1"
			before, err := sqlitetest.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := before.UpsertProject(ctx, domain.ProjectRecord{ID: "mer", Path: "/repo", RegisteredAt: now, Config: testRoleAgents()}); err != nil {
				t.Fatal(err)
			}
			if _, err := before.CreateSession(ctx, domain.SessionRecord{
				ID: id, ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, Mode: mode,
				Activity:       domain.Activity{State: domain.ActivityExited, LastActivityAt: now},
				ProvisionState: domain.SessionProvisionReady, CreatedAt: now, UpdatedAt: now,
				Metadata: domain.SessionMetadata{
					WorkspacePath: "/ws/mer-1", Branch: "ao/mer-1/root",
					RuntimeLaunchID: "launch-1", AgentSessionID: "native", AgentSessionIDLaunchID: "launch-1", RuntimeHandleID: "fake-handle",
					ControllerGeneration: "old", ProviderConversationID: "thread",
				},
			}); err != nil {
				t.Fatal(err)
			}
			original := newManager(before)
			lost := deferredBackground(original)
			original.scheduleLaunchAttempt(id, launchRetryLimit-1, errRoutingTimeout.Error())
			if len(*lost) != 1 {
				t.Fatalf("queued before restart = %d, want 1", len(*lost))
			}
			if err := before.Close(); err != nil {
				t.Fatal(err)
			}

			after, err := sqlite.Open(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer after.Close()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			restarted := newManager(after)
			if err := restarted.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			if mode == domain.SessionModeChat && (len(launcher.checks) != 1 || !launcher.checks[0].ReconnectOnly) {
				t.Fatal("expected one reconnect-only probe")
			}
			queue := deferredBackground(restarted)
			read := func() domain.SessionRecord {
				t.Helper()
				rec, ok, err := after.GetSession(ctx, id)
				if err != nil || !ok || rec.ProvisionAttempts == nil || rec.ProvisionAttempts.Attempts != launchRetryLimit {
					t.Fatalf("third reservation missing: ok=%v err=%v attempts=%+v", ok, err, rec.ProvisionAttempts)
				}
				return rec
			}
			sweep := func() {
				t.Helper()
				if err := restarted.AutoRestartLaunches(ctx); err != nil {
					t.Fatal(err)
				}
			}
			reserved := read()
			state := reserved.ProvisionAttempts
			if state.Done || state.NextRetryAt == nil || !state.NextRetryAt.After(now) || state.LastError != errRoutingTimeout.Error() {
				t.Fatalf("reservation after restart = %+v", state)
			}
			sweep()
			if len(*queue) != 0 {
				t.Fatal("ran before persisted deadline")
			}
			now = *state.NextRetryAt
			withZeroLaunchRetryBackoff(t)
			calls := 0
			restarted.launchRetryResume = func(_ context.Context, got domain.SessionID, attempt int) (RestoreResult, error) {
				calls++
				current := read().ProvisionAttempts
				if got != id || attempt != launchRetryLimit || current.NextRetryAt != nil || current.Done {
					t.Fatalf("resume %s attempt %d state=%+v", got, attempt, current)
				}
				return RestoreResult{}, errRoutingTimeout
			}
			sweep()
			sweep()
			if len(*queue) != 1 {
				t.Fatalf("queued at deadline = %d, want 1, released=%v terminated=%v", len(*queue), reserved.RuntimeReleased(), reserved.IsTerminated)
			}
			drainDeferred(queue)
			// Another sweep read this record before the callback committed Done.
			restarted.considerLaunchRetry(reserved)
			sweep()
			drainDeferred(queue)
			final := read().ProvisionAttempts
			if calls != 1 || !final.Done || final.NextRetryAt != nil {
				t.Fatalf("resume calls = %d, want 1, final=%+v", calls, final)
			}
		})
	}
}

// Inject a failed countdown-to-running write before the fake Resume boundary.
type rejectRunningAttempt struct{ Store }

func (s rejectRunningAttempt) SetSessionProvisionAttemptsUnlessArchived(ctx context.Context, id domain.SessionID, a *domain.SessionProvisionAttempts, now time.Time) (bool, error) {
	if a != nil && !a.Done && a.NextRetryAt == nil {
		return false, context.DeadlineExceeded
	}
	return s.Store.SetSessionProvisionAttemptsUnlessArchived(ctx, id, a, now)
}

func TestAutoRestartThirdAttemptRequiresRunningWrite(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, _ := newChatManager(t, &recordingLauncher{})
	queue := deferredBackground(m)
	rec := seededExitedSession(t, st)
	stub := &resumeStub{st: st, id: rec.ID, fail: func(int) error { return errRoutingTimeout }}
	m.launchRetryResume = stub.resumeForLaunchRetry
	m.scheduleLaunchAttempt(rec.ID, launchRetryLimit-1, errRoutingTimeout.Error())
	m.store = rejectRunningAttempt{st}
	drainDeferred(queue)
	if state := st.sessions[rec.ID].ProvisionAttempts; stub.started != 0 || state == nil || state.NextRetryAt == nil || state.Attempts != launchRetryLimit || state.Done {
		t.Fatalf("failed write: resumes=%d state=%+v", stub.started, state)
	}
	m.store = st
	if err := m.AutoRestartLaunches(t.Context()); err != nil {
		t.Fatal(err)
	}
	drainDeferred(queue)
	if state := st.sessions[rec.ID].ProvisionAttempts; stub.started != 1 || stub.attempt != launchRetryLimit || state == nil || !state.Done {
		t.Fatalf("recovered write: resumes=%d attempt=%d state=%+v", stub.started, stub.attempt, state)
	}
}

func TestAutoRestartStartupThirdImmediateExit(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, _, _ := newLifecycleManager()
	m.dataDir = t.TempDir()
	queue := deferredBackground(m)
	now := time.Unix(1700000000, 0).UTC()
	m.clock = func() time.Time { return now }
	rec := seededExitedSession(t, st)
	rec.ProjectID = "mer"
	rec.CreatedAt = now.Add(-time.Hour)
	rec.Activity.LastActivityAt = now
	rec.Mode = domain.SessionModeTUI
	rec.Metadata.RuntimeHandleID = "dead"
	rec.Metadata.RuntimeLaunchID = "old"
	rec.Metadata.AgentSessionID = "native"
	rec.ProvisionAttempts = &domain.SessionProvisionAttempts{Attempts: launchRetryLimit, Limit: launchRetryLimit, NextRetryAt: &now}
	st.sessions[rec.ID] = rec
	if err := m.Reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !m.interruptedRecovery(st.sessions[rec.ID]) {
		t.Fatal("missing startup recovery intent")
	}
	calls := 0
	m.launchRetryResume = func(_ context.Context, id domain.SessionID, attempt int) (RestoreResult, error) {
		calls++
		if attempt != launchRetryLimit {
			t.Fatalf("unexpected attempt %d", attempt)
		}
		current := st.sessions[id]
		current.Metadata.RuntimeLaunchID = "replacement"
		current.Metadata.RuntimeReleasedLaunchID = ""
		current.Activity.State = domain.ActivityExited
		st.sessions[id] = current
		return RestoreResult{Session: current}, nil
	}
	for range 2 {
		if err := m.AutoRestartLaunches(t.Context()); err != nil {
			t.Fatal(err)
		}
		drainDeferred(queue)
	}
	state := st.sessions[rec.ID].ProvisionAttempts
	if calls != 1 || state == nil || !state.Done || state.Attempts != launchRetryLimit || state.NextRetryAt != nil {
		t.Fatalf("calls=%d state=%+v", calls, state)
	}
}
