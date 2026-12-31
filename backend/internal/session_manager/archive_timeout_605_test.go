package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// Fail exactly the second GetSession during RequestKill: the first is
// cancelAsyncChatSpawn's read, the second is kill's own pre-teardown read.
type archive605ReadDeadline struct {
	*fakeStore
	reads  int
	failAt int
}

func (s *archive605ReadDeadline) GetSession(ctx context.Context, id domain.SessionID) (domain.SessionRecord, bool, error) {
	s.reads++
	if s.reads == s.failAt {
		return domain.SessionRecord{}, false, fmt.Errorf("get session %s: %w", id, context.DeadlineExceeded)
	}
	return s.fakeStore.GetSession(ctx, id)
}

func TestArchive605TimeoutFencesQueuedLaunchRetry(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, _ := newChatManager(t, &recordingLauncher{})
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	rec.Mode = domain.SessionModeTUI
	rec.Harness = domain.HarnessClaudeCode
	st.sessions[rec.ID] = rec
	stub := &resumeStub{st: st, id: rec.ID}
	m.launchRetryResume = stub.resumeForLaunchRetry

	// Schedule a genuine exit retry before the archive request completes.
	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(*deferred) != 1 {
		t.Fatalf("queued retries = %d, want 1", len(*deferred))
	}

	failing := &archive605ReadDeadline{fakeStore: st, failAt: 2}
	m.store = failing
	_, err := m.RequestKill(context.Background(), rec.ID)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "get session") || strings.Contains(err.Error(), "cancel provisioning") {
		t.Fatalf("kill error = %v; want second read deadline", err)
	}
	if row := st.sessions[rec.ID]; row.IsTerminated {
		t.Fatal("failed kill unexpectedly marked terminated")
	}
	if state := st.sessions[rec.ID].ProvisionAttempts; state == nil || !state.ArchiveRequested || !state.Done || state.Attempts != 1 || state.NextRetryAt != nil {
		t.Fatalf("archive intent/budget was not durably recorded: %+v", state)
	}
	t.Logf("RequestKill error: %v; terminated=false; queued retries=%d", err, len(*deferred))

	// Storage responds again; an accepted archive intent must fence the callback.
	drainDeferred(deferred)
	row := st.sessions[rec.ID]
	if stub.started != 0 || row.Activity.State != domain.ActivityExited || row.IsTerminated {
		t.Fatalf("observed resume callbacks=%d, activity=%s, terminated=%v; want no automatic callback, exited, and not falsely terminated", stub.started, row.Activity.State, row.IsTerminated)
	}
	t.Logf("archive fenced: resume callback=%d attempt=%d, activity=%s, terminated=%v", stub.started, stub.attempt, row.Activity.State, row.IsTerminated)

	// A new daemon has no in-memory claim. The durable fence still prevents
	// re-arming the old episode, and also a genuinely new failure hook.
	restarted, _, _ := newChatManager(t, &recordingLauncher{})
	restarted.store = st
	freshQueue := deferredBackground(restarted)
	if err := restarted.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	restarted.scheduleLaunchRetry(rec.ID, wrapSpawnStage(rec.ID, ErrChatController, context.DeadlineExceeded))
	if len(*freshQueue) != 0 {
		t.Fatalf("restarted daemon scheduled %d retries despite archive", len(*freshQueue))
	}
}

// A storage failure before durable intent acceptance must not pretend to
// archive the worker, nor disable an unrelated crash-recovery episode.
type archive605IntentWriteFailure struct{ *fakeStore }

func (s *archive605IntentWriteFailure) RequestSessionLaunchRetryArchive(context.Context, domain.SessionID, int, time.Time) error {
	return context.DeadlineExceeded
}

func TestArchive605UnacceptedIntentPreservesCrashRetry(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, _ := newChatManager(t, &recordingLauncher{})
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	stub := &resumeStub{st: st, id: rec.ID}
	m.launchRetryResume = stub.resumeForLaunchRetry
	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.store = &archive605IntentWriteFailure{st}
	_, err := m.RequestKill(context.Background(), rec.ID)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "archive retry fence") {
		t.Fatalf("unaccepted intent result: %v", err)
	}
	row := st.sessions[rec.ID]
	if row.IsTerminated || launchRetryArchiveRequested(row) {
		t.Fatalf("failed fence write must not claim termination or accepted intent: %+v", row.ProvisionAttempts)
	}
	drainDeferred(deferred)
	if stub.started != 1 || st.sessions[rec.ID].Activity.State != domain.ActivityIdle {
		t.Fatalf("unaccepted archive disabled a genuine retry: %d", stub.started)
	}
}

func TestArchive605ResumeRechecksFenceAfterAdmission(t *testing.T) {
	m, st, rt := newChatManager(t, &recordingLauncher{})
	rec := seededExitedSession(t, st)
	rec.Mode = domain.SessionModeTUI
	st.sessions[rec.ID] = rec
	if err := st.RequestSessionLaunchRetryArchive(context.Background(), rec.ID, launchRetryLimit, m.clock()); err != nil {
		t.Fatal(err)
	}
	_, err := m.resumeAgentWithOperation(context.Background(), rec.ID, false, "launch retry", false)
	if !errors.Is(err, context.Canceled) || rt.created != 0 {
		t.Fatalf("stale automatic resume not fenced: err=%v creates=%d", err, rt.created)
	}
	_, err = m.resumeAgentWithOperation(context.Background(), rec.ID, false, "resume agent", false)
	if !errors.Is(err, context.Canceled) || !launchRetryArchiveRequested(st.sessions[rec.ID]) {
		t.Fatalf("implicit wake/send cancelled archive: %v", err)
	}
	if err := m.beginKillOperation(context.Background(), rec.ID); err != nil {
		t.Fatal(err)
	}
	defer m.endAgentOperation(rec.ID, agentOperationKill)
	_, err = m.ResumeAgentWithMode(context.Background(), rec.ID)
	if !errors.Is(err, ErrResumeInProgress) || !launchRetryArchiveRequested(st.sessions[rec.ID]) {
		t.Fatalf("rejected manual resume erased in-flight archive fence: %v", err)
	}
}

// Normal explicit archive still terminates, and shutdown restoration cannot
// resurrect a session with an accepted archive intent even if it has a stale
// worktree restore marker.
func TestArchive605SuccessfulKillAndBootRestoreFence(t *testing.T) {
	withZeroLaunchRetryBackoff(t)
	m, st, rt := newChatManager(t, &recordingLauncher{})
	deferred := deferredBackground(m)
	rec := seededExitedSession(t, st)
	rec.ProjectID, rec.Mode = "mer", domain.SessionModeTUI
	rec.Metadata.WorkspacePath = ""
	rec.Metadata.Branch = ""
	st.sessions[rec.ID] = rec
	stub := &resumeStub{st: st, id: rec.ID}
	m.launchRetryResume = stub.resumeForLaunchRetry
	if err := m.AutoRestartLaunches(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.RequestKill(context.Background(), rec.ID); err != nil {
		t.Fatal(err)
	}
	if !st.sessions[rec.ID].IsTerminated {
		t.Fatal("normal archive not terminated")
	}
	drainDeferred(deferred)
	if stub.started != 0 {
		t.Fatalf("normal archive launched %d retries", stub.started)
	}
	if err := st.UpsertSessionWorktree(context.Background(), domain.SessionWorktreeRecord{SessionID: rec.ID, RepoName: domain.RootWorkspaceRepoName, Branch: "ao/flap-1/root", WorktreePath: "/work/flap", State: "removed"}); err != nil {
		t.Fatal(err)
	}
	if err := m.RestoreAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rt.created != 0 || !st.sessions[rec.ID].IsTerminated {
		t.Fatal("boot resurrected explicitly archived session")
	}
}

func TestArchive605ExplicitResumeCancelsFence(t *testing.T) {
	launcher := &recordingLauncher{}
	m, st, _ := newChatManager(t, launcher)
	seedChatResumeSession(st, domain.ActivityExited)
	if err := st.RequestSessionLaunchRetryArchive(context.Background(), "mer-1", launchRetryLimit, m.clock()); err != nil {
		t.Fatal(err)
	}
	if err := m.WakeHibernatedChat(context.Background(), "mer-1"); !errors.Is(err, context.Canceled) || len(launcher.started) != 0 {
		t.Fatalf("implicit wake bypassed fence: %v, starts=%d", err, len(launcher.started))
	}
	if _, err := m.ResumeAgentWithMode(context.Background(), "mer-1"); err != nil {
		t.Fatal(err)
	}
	if row := st.sessions["mer-1"]; row.ProvisionAttempts != nil || row.Activity.State != domain.ActivityIdle || len(launcher.started) != 1 {
		t.Fatalf("explicit resume did not clear fence: attempts=%+v state=%v starts=%d", row.ProvisionAttempts, row.Activity.State, len(launcher.started))
	}
}

func TestArchive605RepeatedKillRespectsCompletedCleanup(t *testing.T) {
	ctx := context.Background()
	m, st, ws, rec := newCleanupFixture(t, "echo done")
	jobs := deferredBackground(m)
	result, err := m.RequestKill(ctx, rec.ID)
	if err != nil || !result.CleanupPending || len(*jobs) != 1 {
		t.Fatalf("initial archive: %+v %v", result, err)
	}
	drainDeferred(jobs)
	facts, ok, err := st.GetSessionCleanupFacts(ctx, rec.ID)
	if err != nil || !ok || facts.WorkspaceDisposition != domain.DispositionRemoved || ws.destroyed != 1 {
		t.Fatalf("initial cleanup: %+v %v destroys=%d", facts, err, ws.destroyed)
	}

	result, err = m.RequestKill(ctx, rec.ID)
	if err != nil || !result.Freed || result.CleanupPending || len(*jobs) != 0 {
		t.Fatalf("repeated archive: %+v %v jobs=%d", result, err, len(*jobs))
	}
	again, ok, err := st.GetSessionCleanupFacts(ctx, rec.ID)
	if err != nil || !ok || again.AttemptCount != 1 || again.WorkspaceDisposition != domain.DispositionRemoved {
		t.Fatalf("completed cleanup changed: %+v %v", again, err)
	}

	// A later generation cannot reuse the previous workspace's removal.
	row := st.sessions[rec.ID]
	row.CleanupGeneration++
	st.sessions[rec.ID] = row
	result, err = m.RequestKill(ctx, rec.ID)
	if err != nil || !result.CleanupPending || len(*jobs) != 1 {
		t.Fatalf("stale removal suppressed cleanup: %+v %v jobs=%d", result, err, len(*jobs))
	}
	drainDeferred(jobs)
}
