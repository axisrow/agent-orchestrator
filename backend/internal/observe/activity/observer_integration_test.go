package activity

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/tmux"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/lifecycle"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/storage/sqlite/sqlitetest"
)

func TestObserverIntegrationReconcilesRealTmuxOutputIntoSQLite(t *testing.T) {
	binary, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux unavailable")
	}

	tests := []struct {
		name      string
		output    string
		wantState domain.ActivityState
	}{
		{
			name:      "idle composer repairs missed stop",
			output:    "\n› Write tests for @filename\n\ngpt-5.6-sol low · ~/project\n",
			wantState: domain.ActivityIdle,
		},
		{
			name:      "working marker prevents demotion",
			output:    "\n• Working (3m 10s • esc to interrupt)\n› Add tests\n\ngpt-5.6-sol low · ~/project\n",
			wantState: domain.ActivityActive,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			store, err := sqlitetest.Open(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })

			workspace := t.TempDir()
			now := time.Now().UTC()
			staleAt := now.Add(-3 * time.Minute)
			projectID := domain.ProjectID("ao3115e2e")
			if err := store.UpsertProject(ctx, domain.ProjectRecord{
				ID:           string(projectID),
				Path:         workspace,
				RegisteredAt: staleAt,
			}); err != nil {
				t.Fatal(err)
			}
			session, err := store.CreateSession(ctx, domain.SessionRecord{
				ProjectID:     projectID,
				Kind:          domain.KindWorker,
				Harness:       domain.HarnessCodex,
				Activity:      domain.Activity{State: domain.ActivityActive, LastActivityAt: staleAt},
				FirstSignalAt: staleAt,
				CreatedAt:     staleAt,
				UpdatedAt:     staleAt,
			})
			if err != nil {
				t.Fatal(err)
			}

			runtime := observerFixtureRuntime(t, binary)
			handle, err := runtime.Create(ctx, ports.RuntimeConfig{
				SessionID:     session.ID,
				WorkspacePath: workspace,
				Argv:          []string{"sh", "-c", "printf '%s' " + shellQuote(tt.output) + "; sleep 30"},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = runtime.Destroy(context.Background(), handle) })

			waitForTerminalOutput(t, runtime, handle, "gpt-5.6-sol low · ~/project")
			session.Metadata.RuntimeHandleID = handle.ID
			session.Metadata.RuntimeLaunchID = "launch-1"
			if err := store.UpdateSession(ctx, session); err != nil {
				t.Fatal(err)
			}

			manager := lifecycle.New(store, nil)
			observer := New(
				store,
				manager,
				runtime,
				fakeAgents{domain.HarnessCodex: codex.New()},
				Config{
					StaleAfter: time.Minute,
					Clock:      func() time.Time { return now },
					Logger:     testLogger(),
				},
			)
			if err := observer.Poll(ctx); err != nil {
				t.Fatal(err)
			}

			got, ok, err := store.GetSession(ctx, session.ID)
			if err != nil || !ok {
				t.Fatalf("GetSession: ok=%v err=%v", ok, err)
			}
			if got.Activity.State != tt.wantState {
				t.Fatalf("activity state = %q, want %q", got.Activity.State, tt.wantState)
			}
		})
	}
}

// Keep real tmux fixtures off the user's or other tests' shared server.
// Use a short directory for the Unix socket path limit. A private TMPDIR
// also isolates the legacy default-socket probe, not just the named socket.
func observerFixtureRuntime(t *testing.T, binary string) *tmux.Runtime {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "ao-observer-tmux-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(root) })
	t.Setenv("TMUX_TMPDIR", root)
	t.Setenv("TMUX", "")
	// The private server must not load a user's tmux.conf. Use the same
	// test-only wrapper for the current client and legacy probe.
	wrapper := filepath.Join(root, "tmux")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nexec "+shellQuote(binary)+" -f /dev/null \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	const socket = "ao-observer-fixture"
	// Register before Create: a partially created server is also ours to
	// remove. Cleanup runs before the environment and directory are restored.
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, wrapper, "-L", socket, "kill-server").Run()
	})
	return tmux.New(tmux.Options{Binary: wrapper, LegacyBinary: wrapper, Shell: "/bin/sh", SocketName: socket, Timeout: 5 * time.Second, ReapGrace: 100 * time.Millisecond})
}

func waitForTerminalOutput(t *testing.T, runtime *tmux.Runtime, handle ports.RuntimeHandle, want string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		output, err := runtime.GetOutput(context.Background(), handle, 40)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(output, want) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("terminal output never contained %q", want)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'"
}
