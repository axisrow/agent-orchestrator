package sessionmanager

import (
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func newProviderSwitchWorker() (*Manager, *fakeStore, *fakeRuntime, domain.SessionRecord) {
	m, st, rt, _ := newManager()
	rec := domain.SessionRecord{
		ID: "mer-1", ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		Mode: domain.SessionModeTUI, Activity: domain.Activity{State: domain.ActivityActive},
		Metadata: domain.SessionMetadata{RuntimeHandleID: "tmux-mer-1", RuntimeLaunchID: "original"},
	}
	st.sessions[rec.ID] = rec
	rt.aliveByHandle = map[string]bool{rec.Metadata.RuntimeHandleID: true}
	return m, st, rt, rec
}

func TestProviderSwitchCannotStopReplacedOrManualController(t *testing.T) {
	m, st, rt, rec := newProviderSwitchWorker()
	expected := rec.ControllerOwner()
	for _, launch := range []string{"replacement", domain.ManualClaudeLaunchPrefix + "fixture"} {
		rec.Metadata.RuntimeLaunchID = launch
		st.sessions[rec.ID] = rec
		if _, err := m.ExitAgentForProviderSwitch(t.Context(), rec.ID, expected); err == nil {
			t.Fatal("a stale provider comparison stopped a new controller")
		}
	}
	if _, err := m.ExitAgentForProviderSwitch(t.Context(), rec.ID, rec.ControllerOwner()); err == nil {
		t.Fatal("a matching owner does not authorize an automatic stop of a manual session")
	}
	if rt.destroyed != 0 || st.sessions[rec.ID].Metadata.RuntimeReleasedLaunchID != "" || st.sessions[rec.ID].Activity.State != domain.ActivityActive {
		t.Fatal("rejected switch released or stopped the live terminal")
	}
	if _, err := m.ExitAgent(t.Context(), rec.ID); err != nil || rt.destroyed != 1 {
		t.Fatalf("explicit exit failed: %v, destroyed=%d", err, rt.destroyed)
	}
	if _, err := m.ResumeAgentForProviderSwitch(t.Context(), rec.ID); !errors.Is(err, ports.ErrAgentAuthRequired) || rt.created != 0 {
		t.Fatalf("automatic resume after explicit exit: %v, created=%d", err, rt.created)
	}
}

func TestProviderSwitchStopsMatchingOrdinaryController(t *testing.T) {
	m, _, rt, rec := newProviderSwitchWorker()
	exited, err := m.ExitAgentForProviderSwitch(t.Context(), rec.ID, rec.ControllerOwner())
	if err != nil || exited.Activity.State != domain.ActivityExited || rt.destroyed != 1 {
		t.Fatalf("ordinary worker exit: %v, state=%s, destroyed=%d", err, exited.Activity.State, rt.destroyed)
	}
}

func TestManualClaudeCannotUsePinnedQATarget(t *testing.T) {
	m, _, rt, _ := newManager()
	_, _, _, err := m.Spawn(t.Context(), ports.SpawnConfig{
		ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode,
		RequestedMode: domain.SessionModeTUI, ManualClaude: true, TaskRole: domain.TaskRoleQA,
		QATargetSHA: "0123456789012345678901234567890123456789", ReviewOnly: true, AutoReviewOff: true,
	})
	if !errors.Is(err, ErrQASessionRestricted) || rt.created != 0 {
		t.Fatalf("combined manual/exact-head QA = %v, runtime creations=%d", err, rt.created)
	}
}

func TestSpawnManualClaudeExitsWithoutRecoveryShell(t *testing.T) {
	for _, manual := range []bool{false, true} {
		name := "ordinary"
		if manual {
			name = "manual"
		}
		t.Run(name, func(t *testing.T) {
			m, _, rt, _ := newManager()
			cfg := ports.SpawnConfig{ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessClaudeCode, RequestedMode: domain.SessionModeTUI, ManualClaude: manual}
			rec, _, _, err := m.Spawn(t.Context(), cfg)
			if err != nil {
				t.Fatal(err)
			}
			if rt.created != 1 || rt.lastCfg.ExitOnCommandCompletion != manual || rec.IsManualClaude() != manual {
				t.Fatalf("spawn created=%d, exit-on-completion=%v, manual generation=%v; want one runtime and both flags=%v", rt.created, rt.lastCfg.ExitOnCommandCompletion, rec.IsManualClaude(), manual)
			}
		})
	}
}

func TestManualClaudeWorker(t *testing.T) {
	rt := &fakeRuntime{}
	agent := &launchAuthAgent{recordingAgent: &recordingAgent{}, status: ports.AgentAuthStatusUnauthorized}
	m, st, _ := newExitedResumeManager(t, rt, agent)
	m.browserCapabilities = fixedBrowserCapability("manual-test")
	rec := st.sessions["mer-1"]
	rec.Harness, rec.Mode = domain.HarnessClaudeCode, domain.SessionModeTUI
	st.sessions[rec.ID] = rec
	if _, err := m.ResumeAgentWithMode(t.Context(), rec.ID); !errors.Is(err, ports.ErrAgentAuthRequired) || rt.created != 0 {
		t.Fatalf("ordinary resume must require auth: %v", err)
	}
	agent.workingDir = ""
	ref, err := m.OpenManualClaude(t.Context(), rec.ID, rec.Metadata.RuntimeLaunchID, true)
	if err != nil {
		t.Fatal(err)
	}
	if agent.workingDir != "" || agent.lastLaunch.Prompt != "" || agent.restoreCalls != 0 ||
		agent.launchCalls != 1 || rt.lastCfg.WorkspacePath != rec.Metadata.WorkspacePath ||
		!rt.lastCfg.ExitOnCommandCompletion || rt.lastCfg.Env[EnvRuntimeLaunchID] != ref.Generation ||
		st.sessions[rec.ID].Metadata.Prompt != rec.Metadata.Prompt {
		t.Fatal("manual launch probed auth, replayed a task or lost the worker binding")
	}
	if err := m.Send(t.Context(), rec.ID, "automated task", nil); !errors.Is(err, ports.ErrAgentAuthRequired) {
		t.Fatalf("manual terminal accepted a task: %v", err)
	}
	if launchRetryEligible(st.sessions[rec.ID]) {
		t.Fatal("manual worker eligible for an automatic restart")
	}
	// Native sign-in is owned by Claude. Returning to the worker after it
	// succeeds must not take AO's resume path or re-deliver the old prompt.
	agent.status = ports.AgentAuthStatusAuthorized
	again, err := m.OpenManualClaude(t.Context(), rec.ID, ref.Generation, false)
	if err != nil || again != ref || rt.created != 1 || agent.launchCalls != 1 || agent.restoreCalls != 0 {
		t.Fatalf("reattach = %+v, %v", again, err)
	}
	rt.aliveByHandle[ref.Handle.ID] = false
	if _, err := m.OpenManualClaude(t.Context(), rec.ID, ref.Generation, false); err == nil || rt.created != 1 {
		t.Fatal("reconnected to or relaunched an exited process")
	}
}

func TestManualClaudeRefusesUnverifiedWorker(t *testing.T) {
	for _, name := range []string{"worker", "unknown", "generation", "review", "orchestrator", "terminated", "chat", "harness", "alive", "probe", "ordinary"} {
		t.Run(name, func(t *testing.T) {
			rt := &fakeRuntime{}
			m, st, _ := newExitedResumeManager(t, rt, &recordingAgent{})
			rec := st.sessions["mer-1"]
			rec.Harness, rec.Mode = domain.HarnessClaudeCode, domain.SessionModeTUI
			id, gen, start := rec.ID, rec.Metadata.RuntimeLaunchID, true
			switch name {
			case "worker":
				rec.ID = "other"
			case "unknown":
				id = "absent"
			case "generation":
				gen = "replaced"
			case "review":
				rec.ReviewOnly = true
			case "orchestrator":
				rec.Kind = domain.KindOrchestrator
			case "terminated":
				rec.IsTerminated = true
			case "chat":
				rec.Mode = domain.SessionModeChat
			case "harness":
				rec.Harness = domain.HarnessCodex
			case "alive":
				rt.fencedResult.Liveness = ports.FencedAlive
			case "probe":
				rt.fencedResult.Liveness = ports.FencedUnknown
			case "ordinary":
				start = false
				rec.Activity.State = domain.ActivityIdle
				rt.fencedResult.Liveness = ports.FencedAlive
			}
			st.sessions["mer-1"] = rec
			if _, err := m.OpenManualClaude(t.Context(), id, gen, start); err == nil || rt.created != 0 || rt.destroyed != 0 {
				t.Fatal("unverified worker accessed")
			}
		})
	}
}
