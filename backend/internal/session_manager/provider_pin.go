package sessionmanager

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

// Per-role provider pinning (issue #6156). The pin vocabulary and env mapping
// live in domain + agentcreds; this file only knows which role a session kind
// maps to and where the pin joins the launch env.

// RoleProviderPin returns the provider pin configured for the session's role.
// Exported for the session service's staleness resolution, which must fold the
// same pin into its "what would a relaunch resolve now" comparison.
func RoleProviderPin(kind domain.SessionKind, cfg domain.ProjectConfig) string {
	if kind == domain.KindOrchestrator {
		return cfg.Orchestrator.Provider
	}
	return cfg.Worker.Provider
}

// Resolve the provider once, before the launch auth check and provider stamp.
// Only the per-controller launch gate may read a protected credential.
func (m *Manager) applyLaunchProvider(ctx context.Context, env map[string]string, project domain.ProjectRecord, kind domain.SessionKind, harness domain.AgentHarness, config ports.AgentConfig) error {
	pin := RoleProviderPin(kind, project.Config)
	var entries []agentcreds.GatewayEntry
	if m.providerEntries != nil {
		entries = m.providerEntries(ctx)
	}
	if m.endpoints != nil && harness == domain.HarnessClaudeCode && harnessendpoint.UsesHostDefault(pin, project.ID, entries, env) {
		model := config.Model
		if model == "" {
			model = env["ANTHROPIC_MODEL"]
		}
		overlay, err := m.endpoints.Env(ctx, string(harness), model, config.Effort)
		if err != nil {
			return err
		}
		if overlay != nil {
			// Host-environment mode leaves exactly one credential variable
			// inherited. An explicit empty project override would shadow it.
			for _, key := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
				if _, supplied := overlay[key]; !supplied {
					if _, overridden := env[key]; overridden {
						return harnessendpoint.ErrHostCredentialMissing
					}
				}
			}
			for k, v := range overlay {
				setProtectedEnv(env, k, v, envKeysCaseInsensitive)
			}
			return nil
		}
	}
	for k, v := range agentcreds.ProviderLaunchEnv(pin, project.ID, entries) {
		env[k] = v
	}
	return nil
}
