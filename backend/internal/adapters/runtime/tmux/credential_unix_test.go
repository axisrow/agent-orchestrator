//go:build !windows

package tmux

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestEndpointCredentialDoesNotEnterPaneCommand(t *testing.T) {
	for _, key := range []string{"ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_API_KEY"} {
		t.Run(key, func(t *testing.T) {
			const marker = "inert-'$%#-fixture"
			cfg := ports.RuntimeConfig{WorkspacePath: t.TempDir(), ExitOnCommandCompletion: true, Argv: []string{"/bin/sh", "-c", "test \"$" + key + "\" = \"$EXPECT\""}}
			cfg.Env = map[string]string{key: marker, "ANTHROPIC_BASE_URL": "https://synthetic.invalid"}
			dir := t.TempDir()
			t.Setenv("TMPDIR", dir)
			var child *exec.Cmd
			err := runPane(t.Context(), cfg, "/bin/sh", func(command string) error {
				if strings.Contains(command, "fixture") {
					t.Fatal("secret in argv")
				}
				child = exec.CommandContext(t.Context(), "/bin/sh", "-c", command)
				child.Env = []string{"EXPECT=" + marker}
				return child.Start()
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := child.Wait(); err != nil {
				t.Fatal("credential was not delivered")
			}
			if paths, _ := filepath.Glob(filepath.Join(dir, "ao-pane-*")); len(paths) > 0 {
				t.Fatal("left credential pipe behind")
			}
		})
	}
}
