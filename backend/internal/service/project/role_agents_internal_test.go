package project

import (
	"errors"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/apierr"
)

// requireRoleAgents mirrors the creation UI's contract: a self-hosted,
// non-scratch project names an agent for both roles.
func TestRequireRoleAgentsMirrorsRequiredAgentsCapability(t *testing.T) {
	filled := domain.ProjectConfig{
		Worker:       domain.RoleOverride{Harness: domain.HarnessClaudeCode},
		Orchestrator: domain.RoleOverride{Harness: domain.HarnessCodex},
	}
	if err := requireRoleAgents(domain.ProjectKindSingleRepo, filled); err != nil {
		t.Fatalf("filled config: %v", err)
	}
	if err := requireRoleAgents(domain.ProjectKindWorkspace, filled); err != nil {
		t.Fatalf("filled workspace config: %v", err)
	}

	// Scratch projects keep working without role agents.
	if err := requireRoleAgents(domain.ProjectKindScratch, domain.ProjectConfig{}); err != nil {
		t.Fatalf("scratch project: %v", err)
	}

	err := requireRoleAgents(domain.ProjectKindSingleRepo, domain.ProjectConfig{})
	var apiErr *apierr.Error
	if !errors.As(err, &apiErr) || apiErr.Code != "PROJECT_AGENTS_REQUIRED" {
		t.Fatalf("empty config = %v, want PROJECT_AGENTS_REQUIRED", err)
	}

	partial := domain.ProjectConfig{Worker: domain.RoleOverride{Harness: domain.HarnessCodex}}
	err = requireRoleAgents(domain.ProjectKindWorkspace, partial)
	if err == nil || !strings.Contains(err.Error(), "orchestrator") {
		t.Fatalf("partial config = %v, want error naming the orchestrator role", err)
	}
}
