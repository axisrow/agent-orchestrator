package registry

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/hookutil"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestAgyAdapterIsSelectable(t *testing.T) {
	reg, err := Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := reg.Get("agy"); !ok {
		t.Fatal("Agy is not registered")
	}
	if !domain.AgentHarness("agy").IsKnown() {
		t.Fatal("Agy is not selectable")
	}
}

func TestOpenCodeV2IsSelectable(t *testing.T) {
	reg, err := Build()
	if err != nil {
		t.Fatal(err)
	}
	if _, still := reg.Get("opencode"); still {
		t.Fatal("removed opencode v1 harness must not be registered")
	}
	adapter, ok := reg.Get("opencode-v2")
	if !ok {
		t.Fatal("opencode-v2 is not registered")
	}
	if _, ok := adapter.(ports.Agent); !ok {
		t.Fatal("opencode-v2 does not implement Agent")
	}
	if _, ok := adapter.(ports.AgentAuthChecker); !ok {
		t.Fatal("opencode-v2 does not report authentication")
	}
	if _, ok := adapter.(ports.AgentBinaryResolver); !ok {
		t.Fatal("opencode-v2 does not expose its major-aware binary resolver")
	}
}

// TestGetAgentHooksFootprintIsGitignored enforces a contract every shipped
// (and future) adapter must hold: any file GetAgentHooks writes into a session
// worktree must be covered by a sibling AO-managed self-ignoring .gitignore
// (hookutil.EnsureWorkspaceGitignore). Hook files are untracked, and
// `git worktree remove` (without --force) refuses on any untracked file — an
// uncovered hook file makes every one of that adapter's session workspaces
// permanently undeletable (kill/cleanup can never free them).
func TestGetAgentHooksFootprintIsGitignored(t *testing.T) {
	for _, ha := range Harnessed() {
		t.Run(string(ha.Harness), func(t *testing.T) {
			ws := t.TempDir()
			cfg := ports.WorkspaceHookConfig{
				SessionID:     "proj-1",
				WorkspacePath: ws,
				DataDir:       t.TempDir(),
			}
			ensureAgentBinary(t, string(ha.Harness))
			if err := ha.Agent.GetAgentHooks(context.Background(), cfg); err != nil {
				t.Fatalf("GetAgentHooks: %v", err)
			}
			files := workspaceFiles(t, ws)
			for _, rel := range files {
				gitignorePath := filepath.Join(ws, filepath.Dir(rel), ".gitignore")
				data, err := os.ReadFile(gitignorePath) //nolint:gosec // test-owned temp dir
				if err != nil {
					t.Errorf("hook file %q has no sibling .gitignore (%v); it will keep the session worktree permanently dirty", rel, err)
					continue
				}
				content := string(data)
				if !strings.Contains(content, hookutil.GitignoreSentinel) {
					t.Errorf(".gitignore next to %q is not AO-managed (missing sentinel)", rel)
					continue
				}
				if entry := "/" + filepath.Base(rel); !hasLine(content, entry) {
					t.Errorf(".gitignore next to %q does not list %q", rel, entry)
				}
			}
		})
	}
}

func TestEveryHarnessReportsAuthStatus(t *testing.T) {
	for _, ha := range Harnessed() {
		if _, ok := ha.Agent.(ports.AgentAuthChecker); !ok {
			t.Errorf("%s does not implement ports.AgentAuthChecker", ha.Harness)
		}
	}
}

func TestRegistryIncludesPi(t *testing.T) {
	reg, err := Build()
	if err != nil {
		t.Fatal(err)
	}
	adapter, ok := reg.Get("pi")
	if !ok {
		t.Fatal("registry does not contain pi")
	}
	manifest := adapter.Manifest()
	if manifest.Name != "Pi" {
		t.Fatalf("pi manifest name = %q, want Pi", manifest.Name)
	}

	for _, item := range Harnessed() {
		if item.Harness == "pi" {
			return
		}
	}
	t.Fatal("Harnessed does not contain pi")
}

func TestRegistryIncludesOMP(t *testing.T) {
	reg, err := Build()
	if err != nil {
		t.Fatal(err)
	}
	adapter, ok := reg.Get("omp")
	if !ok {
		t.Fatal("registry does not contain omp")
	}
	manifest := adapter.Manifest()
	if manifest.Name != "OMP" {
		t.Fatalf("omp manifest name = %q, want OMP", manifest.Name)
	}

	for _, item := range Harnessed() {
		if item.Harness == domain.HarnessOMP {
			return
		}
	}
	t.Fatal("Harnessed does not contain omp")
}

// Cut harnesses must not come back through the registry.
func TestCutHarnessesAreNotRegistered(t *testing.T) {
	reg, err := Build()
	if err != nil {
		t.Fatal(err)
	}
	for _, cut := range []string{"kimi", "goose", "memcode", "fx", "qwen", "amp", "autohand", "droid"} {
		if _, still := reg.Get(cut); still {
			t.Errorf("cut harness %q is registered", cut)
		}
	}
}

func TestHarnessedExcludesFakeHarness(t *testing.T) {
	for _, ha := range Harnessed() {
		if ha.Harness == domain.HarnessFake {
			t.Fatal("fake harness must not be returned as a shipped selectable agent")
		}
	}
}

func TestEveryProductionHarnessReportsModelOrModeConfig(t *testing.T) {
	for _, ha := range Harnessed() {
		t.Run(string(ha.Harness), func(t *testing.T) {
			spec, err := ha.Agent.GetConfigSpec(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			for _, field := range spec.Fields {
				if field.Key == "model" || field.Key == "mode" {
					return
				}
			}
			t.Fatalf("%s exposes neither model nor mode configuration: %#v", ha.Harness, spec.Fields)
		})
	}
}

// workspaceFiles returns every regular file under root, relative to root.
func workspaceFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files = append(files, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk workspace: %v", err)
	}
	return files
}

func ensureAgentBinary(t *testing.T, name string) {
	t.Helper()
	dir := t.TempDir()
	binPath := filepath.Join(dir, name)
	version := "0.80.6"
	if name == "omp" {
		version = "17.1.0"
	}
	script := "#!/usr/bin/env sh\nif [ \"${1:-}\" = \"--version\" ]; then\n  echo \"" + name + " " + version + "\"\nfi\nexit 0\n"
	if err := os.WriteFile(binPath, []byte(script), 0755); err != nil {
		t.Fatalf("write fake agent binary %q: %v", binPath, err)
	}

	old := os.Getenv("PATH")
	t.Setenv("PATH", dir+string(os.PathListSeparator)+old)
}

func hasLine(content, line string) bool {
	for _, l := range strings.Split(content, "\n") {
		if strings.TrimSpace(l) == line {
			return true
		}
	}
	return false
}

func TestCodexProxyInFreshAgentRegistry(t *testing.T) {
	value := "socks5h://localhost:1080"
	for _, item := range HarnessedWithCodexProxy(func() string { return value }) {
		if item.Harness != domain.HarnessCodex {
			continue
		}
		agent := item.Agent.(interface {
			AugmentRuntimeEnv(map[string]string, string)
		})
		for _, raw := range []string{value, ""} {
			value = raw
			child := map[string]string{"NO_PROXY": "*"}
			agent.AugmentRuntimeEnv(child, t.TempDir())
			if child["HTTPS_PROXY"] != raw {
				t.Fatal("wrong Codex preference")
			}
		}
		return
	}
	t.Fatal("missing Codex adapter")
}
