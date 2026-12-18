package acp

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"testing"

	acpsdk "github.com/coder/acp-go-sdk"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/chatdriver/persistenthost"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// reconnectSelectOption builds one select catalog option whose choices may name
// their display value differently from the wire value.
func reconnectSelectOption(id, name, category, current string, choices [][2]string) acpsdk.SessionConfigOption {
	optionChoices := make(acpsdk.SessionConfigSelectOptionsUngrouped, 0, len(choices))
	for _, choice := range choices {
		optionChoices = append(optionChoices, acpsdk.SessionConfigSelectOption{
			Value: acpsdk.SessionConfigValueId(choice[0]), Name: choice[1],
		})
	}
	categoryValue := acpsdk.SessionConfigOptionCategory(category)
	return acpsdk.SessionConfigOption{Select: &acpsdk.SessionConfigOptionSelect{
		Id: acpsdk.SessionConfigId(id), Name: name, Category: &categoryValue,
		CurrentValue: acpsdk.SessionConfigValueId(current),
		Options:      acpsdk.SessionConfigSelectOptions{Ungrouped: &optionChoices},
		Type:         "select",
	}}
}

// liveReconnect resumes onto a persistent host that still holds the provider
// session, whose session/new snapshot names every setting at its default. Its
// model option is optional, as Claude Code's is. Upstream #8685's variant
// expansion, model validation and reapply-skip halves ride on config-option
// machinery this fork does not carry, so only the catalog reconciliation is
// exercised here.
func liveReconnect(t *testing.T, resume ports.ChatResumeConfig, modelName string) (*conversation, *fakeAgent) {
	t.Helper()
	initialize, err := json.Marshal(acpsdk.InitializeResponse{
		ProtocolVersion: acpsdk.ProtocolVersionNumber,
		AgentCapabilities: acpsdk.AgentCapabilities{
			SessionCapabilities: acpsdk.SessionCapabilities{Resume: &acpsdk.SessionResumeCapabilities{}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	session, err := json.Marshal(acpsdk.NewSessionResponse{
		SessionId: "provider-session",
		ConfigOptions: []acpsdk.SessionConfigOption{
			reconnectSelectOption("mode", "Mode", "mode", "default", [][2]string{{"default", "default"}, {"acceptEdits", "acceptEdits"}, {"bypassPermissions", "bypassPermissions"}}),
			reconnectSelectOption("model", "Model", "model", "default", [][2]string{{"default", "default"}, {"opus", "opus"}, {"sonnet", "sonnet"}}),
			reconnectSelectOption("effort", "Effort", "thought_level", "default", [][2]string{{"default", "default"}, {"low", "low"}, {"high", "high"}}),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	daemon, host := net.Pipe()
	t.Cleanup(func() { _ = host.Close() })
	agent := &fakeAgent{}
	agent.conn = acpsdk.NewAgentSideConnection(agent, host, host)
	driver := New(Config{
		Harness: domain.HarnessClaudeCode,
		Capabilities: ports.ChatCapabilities{
			ports.ChatCapabilityStreaming: true, ports.ChatCapabilityResume: true,
		},
		Launch: func(context.Context, LaunchConfig) (Launch, error) {
			return Launch{Command: "fake"}, nil
		},
		SessionMode: func(mode ports.PermissionMode) string {
			switch mode {
			case ports.PermissionModeBypassPermissions:
				return "bypassPermissions"
			case ports.PermissionModeAuto:
				return "auto"
			}
			return ""
		},
		SessionOptions: func(settings ports.ChatTurnSettings) []SessionOption {
			var options []SessionOption
			if settings.Model != "" {
				options = append(options, SessionOption{ID: "model", Value: settings.Model, Name: modelName, Optional: true})
			}
			if settings.Effort != "" {
				options = append(options, SessionOption{ID: "effort", Value: settings.Effort})
			}
			return options
		},
	}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	driver.connectHost = func(context.Context, persistenthost.Config) (*persistenthost.Transport, error) {
		return &persistenthost.Transport{
			Stdin: daemon, Stdout: daemon, Reconnected: true,
			ACPState: &persistenthost.ACPState{
				InitializeResult: initialize, SessionResult: session,
				SessionID: "provider-session",
			},
		}, nil
	}

	resume.SessionID, resume.DataDir, resume.WorkspacePath = "ao-session", t.TempDir(), t.TempDir()
	resume.ProviderConversationID, resume.ProviderScopeID = "provider-session", "scope"
	opened, err := driver.Resume(context.Background(), resume)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	conv, ok := opened.(*conversation)
	if !ok {
		t.Fatalf("live reconnect returned %T, want *conversation", opened)
	}
	return conv, agent
}

// A live reconnect rebuilds the catalog from the host's session/new snapshot,
// which predates initial_settings and every change since. Left as is, the
// picker showed the agent's launch default as the session's permission mode
// after every daemon restart, while the provider still ran the mode AO had
// applied. The restored settings move the catalog without a provider
// round-trip; a value the catalog does not offer stays where the snapshot had it.
func TestPersistentACPReconnectShowsRestoredSettingsAsCurrent(t *testing.T) {
	for _, tc := range []struct {
		name        string
		permissions ports.PermissionMode
		model       string
		modelName   string
		effort      string
		want        map[string]string
	}{
		{
			name: "offered", permissions: ports.PermissionModeBypassPermissions, model: "opus", effort: "high",
			want: map[string]string{"mode": "bypassPermissions", "model": "opus", "effort": "high"},
		},
		{
			// A provider may advertise a value under a display name; the
			// reconnect finds it by name, as applyTurnSettings does.
			name: "offered under another name", model: "claude-opus-5-5", modelName: "opus",
			want: map[string]string{"model": "opus"},
		},
		{
			name: "not offered", permissions: ports.PermissionModeAuto, model: "haiku",
			want: map[string]string{"mode": "default", "model": "default", "effort": "default"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conv, _ := liveReconnect(t, ports.ChatResumeConfig{
				Permissions: tc.permissions, Model: tc.model, Effort: tc.effort,
			}, tc.modelName)
			options, err := conv.ListConfigOptions(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			got := map[string]string{}
			for _, option := range options {
				got[option.ID] = option.Current.Select
			}
			for id, want := range tc.want {
				if got[id] != want {
					t.Errorf("%s current = %q, want %q (catalog %v)", id, got[id], want, got)
				}
			}
		})
	}
}

// A provider that rejects an optional restored setting (a model the session
// cannot switch to) has not applied it, so the catalog goes back to the value
// the snapshot had instead of claiming the restored one. setSessionOption's
// invalid-params branch calls revertRestored; this pins the bookkeeping.
func TestPersistentACPReconnectRevertsARejectedRestoredSetting(t *testing.T) {
	conv := &conversation{
		configOptions: []ports.ChatConfigOption{{
			ID: "model", Type: ports.ChatConfigOptionSelect,
			Current: ports.ChatConfigOptionValue{Select: "default"},
			Choices: []ports.ChatConfigOptionChoice{{Value: "default"}, {Value: "opus"}},
		}},
		optionsFor: func(settings ports.ChatTurnSettings) []SessionOption {
			return []SessionOption{{ID: "model", Value: settings.Model, Optional: true}}
		},
	}
	conv.markSettingsApplied(ports.ChatTurnSettings{Model: "opus"})
	if current := conv.configOptionCurrent("model"); current != "opus" {
		t.Fatalf("model current before rejection = %q, want the restored opus", current)
	}
	conv.revertRestored("model")
	if current := conv.configOptionCurrent("model"); current != "default" {
		t.Fatalf("model current after rejection = %q, want the snapshot's default", current)
	}
	// A later acknowledgement clears the restored marker entirely.
	conv.markSettingsApplied(ports.ChatTurnSettings{Model: "opus"})
	conv.applyAcceptedConfigOption("model", ports.ChatConfigOptionValue{Select: "opus"})
	conv.revertRestored("model")
	if current := conv.configOptionCurrent("model"); current != "opus" {
		t.Fatalf("model current after acknowledgement = %q, want the accepted opus", current)
	}
}
