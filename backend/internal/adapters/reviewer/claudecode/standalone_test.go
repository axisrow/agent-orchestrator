package claudecode

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

func TestStandaloneToolIsolation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake reviewer")
	}
	bin, root := t.TempDir(), t.TempDir()
	const script = `#!/bin/sh
set -eu
[ "$HOME" = "$PWD" ] && [ -z "${AO_SESSION_ID-}${GH_TOKEN-}${GITHUB_TOKEN-}${AO_RUN_FILE-}" ] || exit 2
[ "$ANTHROPIC_API_KEY" = "synthetic" ] || exit 3
printf '<%s>' "$@"
cat
`
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, key := range []string{"AO_SESSION_ID", "GH_TOKEN", "GITHUB_TOKEN", "AO_RUN_FILE", "ANTHROPIC_API_KEY"} {
		t.Setenv(key, "synthetic")
	}
	out, err := New().ReviewSnapshot(t.Context(), root, "untrusted diff", domain.AgentConfig{Model: "sonnet", Effort: "high"})
	if err != nil {
		t.Fatal(err)
	}
	for _, part := range []string{"<--model><sonnet><--effort><high>", "<--bare>", "<--no-session-persistence>", "<--tools><>", "<--strict-mcp-config>", "<--disable-slash-commands>", "untrusted diff"} {
		if !strings.Contains(string(out), part) {
			t.Fatalf("missing %s in %s", part, out)
		}
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatalf("left review resources: %v %v", entries, err)
	}
}
