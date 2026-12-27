package subscription

import (
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestNoInheritedSecretsOrRepositoryTools(t *testing.T) {
	t.Setenv("GH_TOKEN", "do-not-send")
	t.Setenv("ANTHROPIC_API_KEY", "do-not-send")
	t.Setenv("OPENAI_API_KEY", "do-not-send")
	for _, h := range []domain.ReviewerHarness{domain.ReviewerCodex, domain.ReviewerClaudeCode} {
		s := Snapshot{Harness: h, Model: "test", Home: t.TempDir()}
		args, env, err := s.args(t.TempDir())
		if err != nil || strings.Contains(strings.Join(env, " "), "do-not-send") {
			t.Fatal("inherited credentials")
		}
		command := strings.Join(args, "|")
		flags := []string{"--no-session-persistence", "--tools||", "--strict-mcp-config", "disableAllHooks", "--disable-slash-commands"}
		if h == domain.ReviewerCodex {
			flags = []string{"--ignore-user-config", "--ignore-rules", "--ephemeral", "--sandbox|read-only", "--disable|shell_tool", "forced_login_method"}
		}
		for _, f := range flags {
			if !strings.Contains(command, f) {
				t.Fatal(f)
			}
		}
	}
}
