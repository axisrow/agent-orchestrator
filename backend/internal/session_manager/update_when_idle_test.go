package sessionmanager

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestBusyHarnessSessionsNamesWhyEachMustWait(t *testing.T) {
	mgr, store, _ := newChatManager(t, &recordingLauncher{})
	now := time.Now()
	seedChatResumeSession(store, domain.ActivityIdle)
	idle := store.sessions["mer-1"]
	for id, change := range map[domain.SessionID]func(*domain.SessionRecord){
		"working":  func(r *domain.SessionRecord) { r.Activity.State = domain.ActivityActive },
		"approval": func(r *domain.SessionRecord) { r.Activity.State = domain.ActivityWaitingInput },
		"starting": func(r *domain.SessionRecord) { r.ProvisionState = domain.SessionProvisionProvisioning },
		// Sessions without a process never hold the update back.
		"asleep":     func(r *domain.SessionRecord) { r.HibernatedAt = &now },
		"exited":     func(r *domain.SessionRecord) { r.Activity.State = domain.ActivityExited },
		"terminated": func(r *domain.SessionRecord) { r.IsTerminated = true },
		"other": func(r *domain.SessionRecord) {
			r.Harness = domain.HarnessClaudeCode
			r.Activity.State = domain.ActivityActive
		},
	} {
		rec := idle
		rec.ID = id
		change(&rec)
		store.sessions[id] = rec
	}
	busy, err := mgr.BusyHarnessSessions(context.Background(), domain.HarnessCodex)
	if err != nil {
		t.Fatal(err)
	}
	got := map[domain.SessionID]domain.SessionWaitReason{}
	for _, wait := range busy {
		got[wait.SessionID] = wait.Reason
	}
	want := map[domain.SessionID]domain.SessionWaitReason{
		"working": domain.SessionWaitWorking, "approval": domain.SessionWaitApproval, "starting": domain.SessionWaitStarting,
	}
	if len(got) != len(want) {
		t.Fatalf("busy = %v, want %v", got, want)
	}
	for id, reason := range want {
		if got[id] != reason {
			t.Fatalf("busy = %v, want %v", got, want)
		}
	}
}

// idleWorkloadRuntime reports that no terminal runs a command.
type idleWorkloadRuntime struct{ *fakeRuntime }

func (idleWorkloadRuntime) RunningWorkloadCommands(context.Context, ports.RuntimeHandle, ports.SupervisedProcessRef) (int, error) {
	return 0, nil
}

type updateHistoryAgent struct {
	*recordingAgent
	err error
}

func (a *updateHistoryAgent) NativeHistoryReadyForUpdate(_ context.Context, ref ports.SessionRef, id string, _ map[string]string) (bool, error) {
	return id == "native-1" && ref.Metadata[ports.MetadataKeyAgentSessionID] == id && a.err == nil, a.err
}

func TestBusyHarnessSessionsKeepsATerminalThatCannotResume(t *testing.T) {
	mgr, store, rt := newChatManager(t, &recordingLauncher{})
	mgr.runtime = idleWorkloadRuntime{rt}
	agent := &updateHistoryAgent{recordingAgent: &recordingAgent{}}
	mgr.agents = singleAgent{agent: agent}
	terminal := func(id domain.SessionID, agentSessionID string) domain.SessionRecord {
		return domain.SessionRecord{ID: id, ProjectID: chatTestProject, Kind: domain.KindWorker,
			Harness: domain.HarnessCodex, Mode: domain.SessionModeTUI,
			Activity: domain.Activity{State: domain.ActivityIdle},
			Metadata: domain.SessionMetadata{WorkspacePath: "/ws/" + string(id), Branch: "ao/" + string(id),
				RuntimeHandleID: "pane-" + string(id), AgentSessionID: agentSessionID, RuntimeLaunchID: "current", AgentSessionIDLaunchID: "current"}}
	}
	store.sessions["resumable"] = terminal("resumable", "native-1")
	// No native conversation id: stopping it would leave nothing to resume.
	store.sessions["fresh-only"] = terminal("fresh-only", "")

	busy, err := mgr.BusyHarnessSessions(context.Background(), domain.HarnessCodex)
	if err != nil {
		t.Fatal(err)
	}
	if len(busy) != 1 || busy[0].SessionID != "fresh-only" || busy[0].Reason != domain.SessionWaitResume {
		t.Fatalf("busy = %+v, want only fresh-only waiting to resume", busy)
	}
}

func TestUpdateWaitsForVerifiedCodexHistory(t *testing.T) {
	rt := idleWorkloadRuntime{&fakeRuntime{}}
	agent := &updateHistoryAgent{recordingAgent: &recordingAgent{}}
	mgr, store, _ := newExitedResumeManager(t, rt, agent)
	rec := store.sessions["mer-1"]
	rec.Mode = domain.SessionModeTUI
	rec.Activity.State = domain.ActivityIdle
	rec.Metadata.AgentSessionID = "native-1"
	check := func(wantBlocked bool) {
		t.Helper()
		store.sessions[rec.ID] = rec
		waits, err := mgr.BusyHarnessSessions(t.Context(), rec.Harness)
		if err != nil || (wantBlocked && (len(waits) != 1 || waits[0].Reason != domain.SessionWaitResume)) || (!wantBlocked && len(waits) != 0) {
			t.Errorf("blocked=%t: waits=%v err=%v", wantBlocked, waits, err)
		}
	}
	rec.Metadata.AgentSessionIDLaunchID = "previous"
	check(true)
	rec.Metadata.AgentSessionIDLaunchID = rec.Metadata.RuntimeLaunchID
	agent.err = errors.New("history unavailable")
	check(true)
	if stopped, err := mgr.StopHarnessSessions(t.Context(), rec.Harness); err == nil || len(stopped) != 0 {
		t.Fatalf("unverified worker stopped: %v err=%v", stopped, err)
	}
	agent.err = nil
	check(false)
	mgr.agents = singleAgent{agent: agent.recordingAgent}
	check(true)
}

func TestUpdateRecoveryRetainsQueueAcrossStoreReadFailure(t *testing.T) {
	launcher := &recordingLauncher{}
	mgr, store, _ := newChatManager(t, launcher)
	seedChatResumeSession(store, domain.ActivityIdle)
	rec := store.sessions["mer-1"]
	at := time.Now().UTC()
	rec.HibernatedAt = &at
	const count = 100
	for i := 0; i < count; i++ {
		rec.ID = domain.SessionID(fmt.Sprintf("mer-%d", i+1))
		rec.Metadata.WorkspacePath = "/ws/" + string(rec.ID)
		rec.Metadata.Branch = "ao/" + string(rec.ID)
		rec.Metadata.ProviderConversationID = "thread-" + string(rec.ID)
		store.sessions[rec.ID] = rec
		mgr.versionRetries.note(rec.ID)
	}
	store.getSessionErr = errors.New("temporary read failure")
	if err := mgr.RetryVersionMoves(t.Context()); !errors.Is(err, store.getSessionErr) || len(mgr.versionRetries.pending()) != count || len(launcher.started) != 0 {
		t.Fatalf("read failure: pending=%d starts=%d err=%v", len(mgr.versionRetries.pending()), len(launcher.started), err)
	}
	store.getSessionErr = nil
	for range 2 {
		if err := mgr.RetryVersionMoves(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if len(mgr.versionRetries.pending()) != 0 || len(launcher.started) != count || len(launcher.drained) != count {
		t.Fatalf("recovery: pending=%d starts=%d drains=%d", len(mgr.versionRetries.pending()), len(launcher.started), len(launcher.drained))
	}
	seen := map[domain.SessionID]bool{}
	for i, id := range launcher.drained {
		start := launcher.started[i]
		if start.SessionID != id || start.ProviderConversationID != "thread-"+string(id) || start.WorkspacePath != "/ws/"+string(id) {
			t.Fatalf("incorrect resume target for %s: %s %s %s", id, start.SessionID, start.ProviderConversationID, start.WorkspacePath)
		}
		if _, ok := store.sessions[id]; !ok || seen[id] {
			t.Fatalf("unexpected or duplicate drain %s", id)
		}
		seen[id] = true
	}
}

func TestResumeAfterUpdateDeliversWhatQueuedWhileStopped(t *testing.T) {
	launcher := &recordingLauncher{}
	mgr, store, _ := newChatManager(t, launcher)
	seedChatResumeSession(store, domain.ActivityIdle)
	rec := store.sessions["mer-1"]
	at := time.Now().UTC()
	rec.HibernatedAt = &at
	store.sessions[rec.ID] = rec

	if err := mgr.ResumeHarnessSessions(context.Background(), []domain.SessionID{rec.ID}); err != nil {
		t.Fatal(err)
	}
	if len(launcher.started) != 1 || len(launcher.drained) != 1 || launcher.drained[0] != rec.ID {
		t.Fatalf("started=%d drained=%v, want one start and its queue delivered", len(launcher.started), launcher.drained)
	}
}

func TestFailedResumeAfterUpdateIsRetriedWithoutTheUser(t *testing.T) {
	providerErr := errors.New("provider failed to start")
	launcher := &recordingLauncher{startErr: providerErr}
	mgr, store, _ := newChatManager(t, launcher)
	seedChatResumeSession(store, domain.ActivityIdle)
	rec := store.sessions["mer-1"]
	at := time.Now().UTC()
	rec.HibernatedAt = &at
	store.sessions[rec.ID] = rec

	if err := mgr.ResumeHarnessSessions(context.Background(), []domain.SessionID{rec.ID}); !errors.Is(err, providerErr) {
		t.Fatalf("resume error = %v, want the provider failure", err)
	}
	if pending := mgr.versionRetries.pending(); len(pending) != 1 || pending[0] != rec.ID {
		t.Fatalf("retries = %v, want the session enrolled", pending)
	}
	// The provider recovers; the retry sweep starts it again.
	launcher.startErr = nil
	if err := mgr.RetryVersionMoves(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(launcher.started) != 2 || len(mgr.versionRetries.pending()) != 0 {
		t.Fatalf("starts=%d retries=%v, want a second start and nothing left to retry", len(launcher.started), mgr.versionRetries.pending())
	}
}

func TestRetryAfterUpdateNeverFallsBackToFreshTerminal(t *testing.T) {
	rt := &fakeRuntime{}
	agent := lostConversationAgent{recordingAgent: &recordingAgent{}}
	mgr, store, _ := newExitedResumeManager(t, rt, agent)
	rec := store.sessions["mer-1"]
	// An in-place update stopped this launch before marking live sessions stale.
	rec.StaleBinary = nil
	store.sessions[rec.ID] = rec
	ctx := context.Background()
	if err := mgr.ResumeHarnessSessions(ctx, []domain.SessionID{rec.ID}); !errors.Is(err, ErrNotResumable) {
		t.Fatalf("initial strict resume = %v, want ErrNotResumable", err)
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := mgr.RetryVersionMoves(ctx); !errors.Is(err, ErrNotResumable) {
			t.Fatalf("retry %d = %v, want ErrNotResumable", attempt+1, err)
		}
		if rt.created != 0 {
			t.Fatalf("retry launched %d fresh terminals after losing native history", rt.created)
		}
		if pending := mgr.versionRetries.pending(); len(pending) != 1 || pending[0] != rec.ID {
			t.Fatalf("retry intent lost: %v", pending)
		}
	}
}

func TestTerminalResumeProbeIssuesNoBrowserCapability(t *testing.T) {
	mgr, store, rt := newChatManager(t, &recordingLauncher{})
	mgr.runtime = idleWorkloadRuntime{rt}
	issuer := &scriptedBrowserCapabilities{}
	mgr.browserCapabilities = issuer
	agent := &recordingAgent{}
	mgr.agents = singleAgent{agent}
	store.sessions["terminal"] = domain.SessionRecord{ID: "terminal", ProjectID: chatTestProject, Kind: domain.KindWorker,
		Harness: domain.HarnessCodex, Mode: domain.SessionModeTUI,
		Activity: domain.Activity{State: domain.ActivityIdle},
		Metadata: domain.SessionMetadata{WorkspacePath: "/ws/terminal", Branch: "ao/terminal",
			RuntimeHandleID: "pane-terminal", AgentSessionID: "native-1"}}

	if _, err := mgr.BusyHarnessSessions(context.Background(), domain.HarnessCodex); err != nil {
		t.Fatal(err)
	}
	if agent.restoreCalls == 0 {
		t.Fatal("the probe never asked the adapter for a restore command")
	}
	if issuer.calls != 0 {
		t.Fatalf("the resume probe issued %d browser capabilities; a probe is not a launch and must not mint credentials", issuer.calls)
	}
}
