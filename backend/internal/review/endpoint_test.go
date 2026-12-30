package review

import (
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/harnessendpoint"
)

func TestEndpointReviewerScope(t *testing.T) {
	keyring.MockInit()
	l := &agentLauncher{}
	WithEndpoints(harnessendpoint.ForDataDir(t.TempDir(), "one"))(l)
	if _, err := l.endpoints.Save(t.Context(), "claude-code", harnessendpoint.Input{Profile: harnessendpoint.Profile{BaseURL: "https://fixture.invalid", Model: "demo"}, APIKey: "review-fixture-value"}); err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"normal", "standalone", "direct", "other"} {
		spec := LaunchSpec{Harness: domain.ReviewerClaudeCode, ProjectID: "project"}
		env := map[string]string{}
		switch mode {
		case "standalone":
			spec.Standalone = &StandaloneTarget{}
		case "direct":
			env["ANTHROPIC_BASE_URL"] = ""
		case "other":
			spec.Harness = domain.ReviewerCodex
		}
		if err := l.applyEndpoint(t.Context(), spec, env); err != nil {
			t.Fatal(err)
		}
		if (env["ANTHROPIC_AUTH_TOKEN"] != "") != (mode == "normal") {
			t.Fatalf("unexpected reviewer provider in %s", mode)
		}
	}
}
