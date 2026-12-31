package grok

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestGrokTrustBoundaries(t *testing.T) {
	dataDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	const grant = "AO_GROK_TRUST_WORKTREE_ROOT"
	root := filepath.Join(dataDir, "worktrees", "demo")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	t.Setenv(grant, "")
	file := filepath.Join(home, "trusted_folders.toml")
	cfg := ports.LaunchConfig{DataDir: dataDir, SessionID: "test-1", WorkspacePath: filepath.Join(root, "test-1"), Env: map[string]string{grant: root}}
	if err := os.Mkdir(cfg.WorkspacePath, 0o700); err != nil {
		t.Fatal(err)
	}
	git := filepath.Join(cfg.WorkspacePath, ".git")
	if err := os.WriteFile(git, []byte("gitdir: /fixture/.git/worktrees/test-1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plugin := New()
	ctx := context.Background()
	unchanged := func(cfg ports.LaunchConfig) {
		t.Helper()
		if err := plugin.PreLaunch(ctx, cfg); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatalf("unexpected trust write: %v", err)
		}
	}
	unchanged(cfg) // A project cannot grant itself trust.
	t.Setenv(grant, filepath.Dir(root))
	unchanged(cfg) // No recursive grants.
	t.Setenv(grant, root)
	outside := cfg
	outside.DataDir = t.TempDir()
	unchanged(outside)
	wrong := cfg
	wrong.SessionID = "test-2"
	unchanged(wrong)
	for _, key := range []string{"HOME", "GROK_HOME"} {
		other := cfg
		other.Env = map[string]string{key: t.TempDir()}
		if err := plugin.PreLaunch(ctx, other); err == nil {
			t.Fatalf("accepted %s override", key)
		}
	}
	linked := cfg
	linked.SessionID = "linked"
	linked.WorkspacePath = filepath.Join(root, linked.SessionID)
	if err := os.Symlink(cfg.WorkspacePath, linked.WorkspacePath); err == nil {
		if err := plugin.PreLaunch(ctx, linked); err == nil {
			t.Fatal("accepted linked workspace")
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("wrote on rejected launch")
	}
	for _, data := range []string{"[invalid", "folders = 1", fmt.Sprintf("[folders.%q]\ntrusted = false\n", root), fmt.Sprintf("[folders.%q]\ntrusted = false\n", cfg.WorkspacePath)} {
		if err := os.WriteFile(file, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := plugin.PreLaunch(ctx, cfg); err == nil {
			t.Fatal("accepted invalid or denied trust")
		}
		if got, err := os.ReadFile(file); err != nil || string(got) != data {
			t.Fatalf("modified existing decision: %q %v", got, err)
		}
	}
	target := filepath.Join(home, "linked.toml")
	if err := os.Rename(file, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, file); err == nil {
		if err := plugin.PreLaunch(ctx, cfg); err == nil {
			t.Fatal("accepted linked trust file")
		}
		if _, err := os.Readlink(file); err != nil {
			t.Fatal("replaced linked trust file")
		}
		if err := os.Remove(file); err != nil {
			t.Fatal(err)
		}
	}
	const prefix = "# preserved\n[folders.'/other']\ntrusted = false"
	if err := os.WriteFile(file, []byte(prefix), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := plugin.PreLaunch(ctx, cfg); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(file); err != nil || !strings.HasPrefix(string(got), prefix) || strings.Count(string(got), "trusted = true") != 1 {
		t.Fatalf("non-idempotent trust: %q %v", got, err)
	}
}
