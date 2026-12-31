package sessionmanager

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/grok"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestGrokFirstWorktree(t *testing.T) {
	dataDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dataDir, "worktrees", "demo")
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	t.Setenv("GROK_HOME", home)
	t.Setenv("AO_GROK_TRUST_WORKTREE_ROOT", root)
	m := New(Deps{DataDir: dataDir})
	for _, id := range []string{"demo-1", "demo-2"} {
		path := filepath.Join(root, id)
		if err := os.Mkdir(path, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, ".git"), []byte("gitdir: /fixture/.git/worktrees/"+id+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := m.prepareWorkspace(context.Background(), grok.New(), domain.SessionID(id), path, "", "", ports.AgentConfig{}, nil); err != nil {
			t.Fatal(err)
		}
		// A fresh CLI would present its dialog unless this exact key exists before start.
		data, err := os.ReadFile(filepath.Join(home, "trusted_folders.toml"))
		if err != nil {
			t.Fatal(err)
		}
		var trust struct {
			Folders map[string]struct{ Trusted bool }
		}
		if err := toml.Unmarshal(data, &trust); err != nil || !trust.Folders[path].Trusted || !trust.Folders[filepath.Join(root, "demo-1")].Trusted || trust.Folders[root].Trusted {
			t.Fatalf("wrong trust entries: %s (%v)", data, err)
		}
	}
}

func TestGrokDialogBlocksDelivery(t *testing.T) {
	for _, tc := range []struct {
		name, screen string
		block        bool
	}{
		{"plain", "Do you trust the contents of this directory?", true},
		{"wrapped", "Do you trust the contents\r\n of this directory?", true},
		{"boxed", "│ Do you \x1b[32mtrust the│\r\n│ contents of this directory?\x1b[0m │", true},
		{"ready", "Type a message", false},
		{"unrelated", "Do you trust the contents of this document?", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &fakeRuntime{outputs: []string{tc.screen + "\nGrok Build"}}
			msg := &fakeMessenger{}
			st := newFakeStore()
			st.sessions["demo-1"] = pastStartupGate(domain.SessionRecord{ID: "demo-1", ProjectID: "demo", Kind: domain.KindWorker})
			m := New(Deps{Store: st, Runtime: rt, Messenger: msg})
			const task = "run no commands"
			err := m.deliverAfterStartPrompt(context.Background(), grok.New(), ports.LaunchConfig{}, ports.RuntimeHandle{}, "demo-1", task)
			if tc.block {
				if err == nil || !strings.Contains(err.Error(), "folder trust") || len(msg.msgs) != 0 {
					t.Fatalf("dialog received %q, error %v", msg.msgs, err)
				}
			} else if err != nil || len(msg.msgs) != 1 || msg.msgs[0] != task {
				t.Fatalf("delivery %q, error %v", msg.msgs, err)
			}
		})
	}
}
