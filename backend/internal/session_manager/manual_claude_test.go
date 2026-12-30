package sessionmanager

import (
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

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
