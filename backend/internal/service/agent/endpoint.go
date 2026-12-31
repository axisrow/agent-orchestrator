package agent

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/pkg/agentcreds"
)

// Account settings own this catalog. A picker refresh must never send an
// implicit probe, mix in cached native models, or change the saved default.
func (s *Service) endpointCatalog(ctx context.Context, agent, scope string) (ports.AgentModelCatalog, bool, error) {
	var catalog ports.AgentModelCatalog
	if s.endpoints == nil || agent != string(domain.HarnessClaudeCode) {
		return catalog, false, nil
	}
	if _, cloud := credentialTypeFromScope(scope); cloud {
		return catalog, false, nil
	}
	status, err := s.endpoints.Status(agent)
	if err != nil || !status.Configured {
		return catalog, false, err
	}
	if id, role, ok := roleScopeParts(scope); ok && s.projects != nil {
		project, found, err := s.projects.GetProject(ctx, id)
		if err != nil {
			return catalog, false, err
		}
		if found {
			var entries []agentcreds.GatewayEntry
			if s.providerEntries != nil {
				entries = s.providerEntries(ctx)
			}
			pin := roleProvider(project.Config, role)
			if !harnessendpoint.UsesHostDefault(pin, id, entries, project.Config.Env) {
				return catalog, false, nil
			}
		}
	}
	if s.savedDefaultLaunchEnv != nil {
		env, err := s.savedDefaultLaunchEnv(ctx, domain.HarnessClaudeCode)
		if err != nil || !harnessendpoint.UsesHostDefault("", "", nil, env) {
			return catalog, false, err
		}
	}
	catalog = ports.AgentModelCatalog{AgentID: agent, SelectionMode: ports.ModelSelectionCatalog, CustomModelEntry: ports.CustomModelEntryNone, Source: "configured", FetchedAt: s.now(), RefreshState: "idle"}
	for _, id := range status.Models {
		item := ports.AgentModelInfo{ID: id, Label: id, IsDefault: id == status.Model}
		if status.MaxContextTokens != nil {
			item.ContextWindow = int64(*status.MaxContextTokens)
		}
		if status.Effort != "" {
			item.Efforts = harnessendpoint.EffortLevels
			item.DefaultEffort = status.Effort
			item.EffortsSeeded = true
		}
		catalog.Models = append(catalog.Models, item)
	}
	return catalog, true, nil
}

func roleProvider(cfg domain.ProjectConfig, role string) string {
	switch role {
	case "orchestrator":
		return cfg.Orchestrator.Provider
	case "reviewer":
		if len(cfg.Reviewers) > 0 {
			return cfg.Reviewers[0].Provider
		}
		return ""
	default:
		return cfg.Worker.Provider
	}
}
