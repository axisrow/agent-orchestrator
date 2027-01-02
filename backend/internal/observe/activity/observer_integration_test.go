package activity

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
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
		if goruntime.GOOS == "linux" && os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatalf("Linux CI promises tmux: %v", err)
		}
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

			fixtureID := domain.RuntimeHandleName(string(session.ID))
			runtime := observerFixtureRuntime(t, binary, fixtureID)
			handle, err := runtime.Create(ctx, ports.RuntimeConfig{
				SessionID:     session.ID,
				WorkspacePath: workspace,
				Argv:          []string{"sh", "-c", "printf '%s' " + shellQuote(tt.output) + "; sleep 30"},
			})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := runtime.Destroy(ctx, handle); err != nil {
					t.Errorf("destroy observer fixture: %v", err)
				}
			})

			if handle.ID != fixtureID {
				t.Fatalf("fixture handle = %q, want sentinel handle %q", handle.ID, fixtureID)
			}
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
func observerFixtureRuntime(t *testing.T, binary, sessionID string) *tmux.Runtime {
	t.Helper()
	root, err := os.MkdirTemp("/tmp", "ao-observer-tmux-")
	if err != nil {
		t.Fatal(err)
	}
	createdRoot := root
	t.Cleanup(func() { _ = os.RemoveAll(createdRoot) })
	root, err = filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("TMUX_TMPDIR", root)
	t.Setenv("TMUX", "")
	// The private server must not load a user's tmux.conf. Use the same
	// test-only wrapper for the current client and legacy probe.
	wrapper := filepath.Join(root, "tmux")
	if err := os.WriteFile(wrapper, []byte("#!/bin/sh\nTMUX_TMPDIR="+shellQuote(root)+"\nexport TMUX_TMPDIR\nunset TMUX\nexec "+shellQuote(binary)+" -f /dev/null \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	const socket = "ao-observer-fixture"
	// A synthetic legacy/default server in this same private namespace has
	// the exact same handle but a different cwd and a stable identity.
	// Register its cleanup before startup, even if creation partially fails.
	var legacyPath string
	t.Cleanup(func() {
		stopObserverFixtureServer(t, wrapper, "default", legacyPath)
	})
	if _, err := observerFixtureCommand(wrapper, "default", "new-session", "-d", "-s", sessionID, "-c", root, "exec sleep 120"); err != nil {
		t.Fatal(err)
	}
	out, err := observerFixtureCommand(wrapper, "default", "display-message", "-p", "-t", sessionID, "#{socket_path}")
	if err != nil {
		t.Fatal(err)
	}
	path := strings.TrimSpace(string(out))
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.Base(path) != "default" {
		t.Fatalf("default sentinel socket is not in the private directory: %q", path)
	}
	legacyPath = path
	if _, err := observerFixtureCommand(wrapper, "default", "set-option", "-t", sessionID, "@ao-observer-sentinel", "fixture-default"); err != nil {
		t.Fatal(err)
	}
	const identity = "#{session_id}|#{pane_id}|#{pane_pid}|#{pane_current_path}|#{@ao-observer-sentinel}"
	var before []byte
	deadline := time.Now().Add(5 * time.Second)
	for {
		before, err = observerFixtureCommand(wrapper, "default", "display-message", "-p", "-t", sessionID, identity)
		if err == nil && strings.HasSuffix(strings.TrimSpace(string(before)), "|"+root+"|fixture-default") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("read default sentinel identity: %q, err=%v", before, err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// Register before Create; LIFO cleanup destroys the runtime first,
	// then removes the named server and checks the untouched default sentinel.
	// Both server checks occur before restoring the environment/removing root.
	t.Cleanup(func() {
		stopObserverFixtureServer(t, wrapper, socket, filepath.Join(filepath.Dir(legacyPath), socket))
		after, err := observerFixtureCommand(wrapper, "default", "display-message", "-p", "-t", sessionID, identity)
		if err != nil || string(after) != string(before) {
			t.Errorf("default sentinel changed: before=%q after=%q err=%v", before, after, err)
		}
	})
	return tmux.New(tmux.Options{Binary: wrapper, LegacyBinary: wrapper, Shell: "/bin/sh", SocketName: socket, Timeout: 5 * time.Second, ReapGrace: 100 * time.Millisecond})
}

// Every fixture command invokes the wrapper pinned to a test-owned root.
func observerFixtureCommand(wrapper, socket string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, wrapper, append([]string{"-L", socket}, args...)...).CombinedOutput()
}

func stopObserverFixtureServer(t *testing.T, wrapper, socket, path string) {
	t.Helper()
	out, killErr := observerFixtureCommand(wrapper, socket, "kill-server")
	if path == "" {
		// Startup already failed before the socket could be identified.
		return
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := os.Lstat(path)
		if os.IsNotExist(err) {
			return
		}
		if err != nil || time.Now().After(deadline) {
			t.Errorf("private socket %q not proved removed: stat=%v kill=%v output=%q", socket, err, killErr, out)
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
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
