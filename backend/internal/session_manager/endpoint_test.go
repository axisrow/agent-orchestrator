package sessionmanager

import (
	"context"
	"errors"
	"path/filepath"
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

// An explicit path to the host's ordinary Claude directory is not a separate
// account binding; the manual start must preserve the directory and use the
// selected host profile.
func TestManualLaunchUsesHostProfileWithDefaultConfigDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	store := harnessendpoint.ForDataDir(t.TempDir(), "verified")
	const marker = "synthetic-session-only-marker"
	const endpoint = "https://fixture.invalid/anthropic"
	if _, err := store.Save(t.Context(), "claude-code", harnessendpoint.Input{Profile: harnessendpoint.Profile{BaseURL: endpoint, Model: "fixture", Models: []string{"fixture"}}, APIKey: marker, StorageMode: harnessendpoint.CredentialModeSession}); err != nil {
		t.Fatal(err)
	}
	rt := &fakeRuntime{}
	agent := &launchAuthAgent{recordingAgent: &recordingAgent{}, status: ports.AgentAuthStatusUnauthorized}
	m, st, _ := newExitedResumeManager(t, rt, agent)
	m.endpoints = store
	rec := st.sessions["mer-1"]
	rec.Harness, rec.Mode = domain.HarnessClaudeCode, domain.SessionModeTUI
	st.sessions[rec.ID] = rec
	project := st.projects["mer"]
	dir := filepath.Join(home, ".claude")
	project.Config.Env = map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": dir}
	st.projects["mer"] = project
	if _, err := m.OpenManualClaude(t.Context(), rec.ID, rec.Metadata.RuntimeLaunchID, true); err != nil {
		t.Fatal(err)
	}
	env := rt.lastCfg.Env
	if env["CLAUDE_CONFIG_DIR"] != dir || env["ANTHROPIC_BASE_URL"] != endpoint || env["ANTHROPIC_MODEL"] != "fixture" || env["ANTHROPIC_AUTH_TOKEN"] != marker {
		t.Fatal("manual launch lost the host profile or config isolation")
	}
	if agent.env != nil || agent.lastLaunch.Prompt != "" {
		t.Fatal("manual launch unexpectedly issued a task or auth probe")
	}
}

func TestHostEnvLaunchRefusesExplicitBlankCredentialOverride(t *testing.T) {
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "synthetic-inherited-marker")
	store := harnessendpoint.ForDataDir(t.TempDir(), "verified")
	if _, err := store.Save(t.Context(), "claude-code", harnessendpoint.Input{Profile: harnessendpoint.Profile{BaseURL: "https://fixture.invalid", Model: "fixture", Models: []string{"fixture"}}, StorageMode: harnessendpoint.CredentialModeHostEnv}); err != nil {
		t.Fatal(err)
	}
	m := &Manager{endpoints: store}
	if err := m.applyLaunchProvider(t.Context(), map[string]string{"ANTHROPIC_AUTH_TOKEN": ""}, domain.ProjectRecord{ID: "fixture"}, domain.KindWorker, domain.HarnessClaudeCode, ports.AgentConfig{}); !errors.Is(err, harnessendpoint.ErrHostCredentialMissing) {
		t.Fatal("blank project override must refuse launch")
	}
	env := map[string]string{}
	if err := m.applyLaunchProvider(t.Context(), env, domain.ProjectRecord{ID: "fixture"}, domain.KindWorker, domain.HarnessClaudeCode, ports.AgentConfig{}); err != nil {
		t.Fatal(err)
	}
	if _, ok := env["ANTHROPIC_AUTH_TOKEN"]; ok {
		t.Fatal("host mode must not copy the host key")
	}
}
