package agent

import (
	"context"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
)

func TestEndpointCatalogFollowsLaunchScope(t *testing.T) {
	keyring.MockInit()
	const harness = "claude-code"
	dir := t.TempDir()
	input := harnessendpoint.Input{Profile: harnessendpoint.Profile{BaseURL: "https://fixture.invalid", Model: "second", Models: []string{"first", "second"}, Effort: "max"}, APIKey: "isolated-fixture-value"}
	if _, err := harnessendpoint.ForDataDir(dir, "one").Save(t.Context(), harness, input); err != nil {
		t.Fatal(err)
	}
	svc := &Service{now: time.Now, endpoints: harnessendpoint.ForDataDir(dir, "one"), projects: &fakeProjectLookup{records: map[string]domain.ProjectRecord{
		"project": {ID: "project", Config: domain.ProjectConfig{Orchestrator: domain.RoleOverride{Provider: "direct"}}},
	}}}
	// No discoverer or credentials are available to the picker.
	keyring.MockInit()
	for _, refresh := range []bool{false, true} {
		cat, err := svc.ModelCatalog(t.Context(), harness, "project@role:worker", refresh)
		if err != nil || len(cat.Models) != 2 || cat.Models[0].IsDefault || !cat.Models[1].IsDefault || cat.Models[1].ID != "second" || cat.Models[1].DefaultEffort != "max" || cat.Models[1].ContextWindow != 0 {
			t.Fatal("lost the explicit default or guessed a context")
		}
	}
	for _, scope := range []string{"project@role:orchestrator", "@cred:anthropic_api_key"} {
		if _, ok, err := svc.endpointCatalog(t.Context(), harness, scope); ok || err != nil {
			t.Fatal("returned a host catalog for a pinned or cloud account")
		}
	}
	svc.savedDefaultLaunchEnv = func(context.Context, domain.AgentHarness) (map[string]string, error) {
		return map[string]string{"CLAUDE_CONFIG_DIR": "/test/account"}, nil
	}
	if _, ok, err := svc.endpointCatalog(t.Context(), harness, ""); ok || err != nil {
		t.Fatal("host defaults shadowed a saved account")
	}
}
