package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReviewBotSingleRepositoryManualAndShadowDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "review.json")
	raw := `{"Scope":{"AppID":1,"ActorID":2,"InstallationID":3,"RepositoryID":4,"Repository":"axisrow/agent-orchestrator","Login":"test-app"}}`
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := readBotSettings(path)
	if err != nil || c.Automatic || c.Publish {
		t.Fatal(c, err)
	}
	for _, bad := range []string{strings.Replace(raw, "axisrow", "OrchestratorInc", 1), strings.TrimSuffix(raw, "}") + `,"Profiles":[{"AccountID":"device-codex"}]}`, strings.TrimSuffix(raw, "}") + `,"Token":"fixture"}`, raw + "{}"} {
		if err := os.WriteFile(path, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readBotSettings(path); err == nil {
			t.Fatal("unsafe configuration")
		}
	}
}
