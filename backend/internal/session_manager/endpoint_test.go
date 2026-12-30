package sessionmanager

import (
	"context"
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

func TestEndpointWorkerLaunch(t *testing.T) {
	keyring.MockInit()
	dir := t.TempDir()
	const marker = "synthetic-launch-marker"
	const profileURL = "https://fixture.invalid/anthropic"
	n := 1000000
	input := harnessendpoint.Input{Profile: harnessendpoint.Profile{BaseURL: profileURL, Model: "demo[1m]", Models: []string{"demo[1m]", "flash"}, Subagent: "flash", MaxContextTokens: &n, Effort: "max"}, APIKey: marker}
	if _, err := harnessendpoint.ForDataDir(dir, "verified").Save(t.Context(), "claude-code", input); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"manual", "authorized", "unauthorized", "direct", "pin", "project", "account", "different harness", "missing credential", "native"} {
		t.Run(mode, func(t *testing.T) {
			rt := &fakeRuntime{}
			agent := &launchAuthAgent{recordingAgent: &recordingAgent{}, status: ports.AgentAuthStatusAuthorized}
			m, st, _ := newExitedResumeManager(t, rt, agent)
			m.endpoints = harnessendpoint.ForDataDir(dir, "verified")
			rec := st.sessions["mer-1"]
			rec.Harness, rec.Mode = domain.HarnessClaudeCode, domain.SessionModeTUI
			st.sessions[rec.ID] = rec
			project := st.projects["mer"]
			switch mode {
			case "manual":
				agent.status = ports.AgentAuthStatusUnauthorized
				if _, err := m.OpenManualClaude(t.Context(), rec.ID, rec.Metadata.RuntimeLaunchID, true); err != nil {
					t.Fatal(err)
				}
				if agent.env != nil || agent.lastLaunch.Prompt != "" {
					t.Fatal("manual launch triggered a task")
				}
			case "unauthorized":
				agent.status = ports.AgentAuthStatusUnauthorized
				if _, err := m.ResumeAgentWithMode(t.Context(), rec.ID); err == nil || rt.created != 0 || agent.env["ANTHROPIC_AUTH_TOKEN"] != marker {
					t.Fatal("launch auth bypassed or used unrelated account")
				}
				return
			case "authorized":
				if _, err := m.ResumeAgentWithMode(t.Context(), rec.ID); err != nil {
					t.Fatal(err)
				}
				if agent.env["ANTHROPIC_AUTH_TOKEN"] != marker {
					t.Fatal("wrong credential at launch validation")
				}
			case "missing credential":
				keyring.MockInit()
				if _, err := m.OpenManualClaude(t.Context(), rec.ID, rec.Metadata.RuntimeLaunchID, true); err == nil || rt.created != 0 {
					t.Fatal("silently launched native after vault error")
				}
				return
			default:
				env := map[string]string{}
				switch mode {
				case "native":
					if _, err := m.endpoints.Delete("claude-code"); err != nil {
						t.Fatal(err)
					}
				case "pin", "direct":
					project.Config.Worker.Provider = "direct"
					if mode == "pin" {
						project.Config.Worker.Provider = "https://pinned.invalid"
						m.providerEntries = func(context.Context) []agentcreds.GatewayEntry {
							return []agentcreds.GatewayEntry{{Scope: "app", BaseURL: "https://pinned.invalid", Token: "other"}}
						}
					}
				case "project":
					env["ANTHROPIC_BASE_URL"] = "https://pinned.invalid"
				case "account":
					env["CLAUDE_CONFIG_DIR"] = "/fixture/account"
				case "different harness":
					rec.Harness = domain.HarnessCodex
				}
				if err := m.applyLaunchProvider(t.Context(), env, project, rec.Kind, rec.Harness, ports.AgentConfig{}); err != nil {
					t.Fatal(err)
				}
				if env["ANTHROPIC_AUTH_TOKEN"] == marker || env["ANTHROPIC_BASE_URL"] == profileURL || env["CLAUDE_CODE_SUBAGENT_MODEL"] != "" {
					t.Fatal("profile escaped its scope")
				}
				if mode == "pin" && env["ANTHROPIC_AUTH_TOKEN"] != "other" {
					t.Fatal("lost pinned gateway")
				}
				return
			}
			env := rt.lastCfg.Env
			if env["ANTHROPIC_AUTH_TOKEN"] != marker || env["ANTHROPIC_MODEL"] != "demo[1m]" || env["CLAUDE_CODE_MAX_CONTEXT_TOKENS"] != "1000000" || env["CLAUDE_CODE_EFFORT_LEVEL"] != "max" || env["CLAUDE_CODE_SUBAGENT_MODEL"] != "flash" {
				t.Fatal("inconsistent launch profile")
			}
		})
	}
}
