package runtimeselect

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// TestDefaultTmuxReconnectReal exercises the production selector and actual
// tmux server/client on a private socket. It never uses system/default sockets
// or a provider CLI. Reconstructing the router with a native opt-in simulates
// a daemon restart with changed preference and proves the saved tmux handle
// still attaches to exactly the same server and pane.
func TestDefaultTmuxReconnectReal(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("Unix tmux selector")
	}
	binary := os.Getenv("AO_TMUX_BINARY")
	if binary == "" {
		var err error
		binary, err = exec.LookPath("tmux")
		if err != nil {
			if os.Getenv("CI") != "" {
				t.Fatal("required CI tmux fixture executable missing", err)
			}
			t.Skip("tmux unavailable locally")
		}
	}
	tmp, err := os.MkdirTemp("/tmp", "ao803-tmux-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	socket := fmt.Sprintf("ao803-isolated-%d", os.Getpid())
	home := filepath.Join(tmp, "home")
	if err = os.Mkdir(home, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("TMUX", "")
	t.Setenv("TMUX_PANE", "")
	t.Setenv("TMUX_TMPDIR", tmp)
	t.Setenv("AO_TMUX_SOCKET_NAME", socket)
	t.Setenv("AO_TMUX_BINARY", binary)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	tmuxCmd := func(ctx context.Context, args ...string) (string, error) {
		out, err := exec.CommandContext(ctx, binary, append([]string{"-L", socket}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = tmuxCmd(c, "kill-server")
	}()
	session := "ao803-default-fixture"
	rt := New(nil, filepath.Join(tmp, "running.json"))
	h, err := rt.Create(ctx, ports.RuntimeConfig{SessionID: domain.SessionID(session), WorkspacePath: home, Argv: []string{"/bin/sh", "-i"}, Env: map[string]string{"PS1": "AO803_PROMPT> "}, ExitOnCommandCompletion: true})
	if err != nil || h.ID != session || IsDirectHandle(h.ID) {
		t.Fatalf("default Create=%+v err=%v", h, err)
	}
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = rt.Destroy(c, h)
	}()
	list, err := tmuxCmd(ctx, "list-sessions", "-F", "#{session_name}")
	if err != nil || list != session {
		t.Fatal("list", list, err)
	}
	serverPID, ok := rt.ServerPID(ctx)
	if !ok || serverPID <= 1 {
		t.Fatal("server PID", serverPID)
	}
	panePID, err := tmuxCmd(ctx, "list-panes", "-s", "-t", "="+session, "-F", "#{pane_pid}")
	if err != nil || panePID == "" {
		t.Fatal("pane PID", panePID, err)
	}
	waitFor := func(description string, check func() bool) {
		t.Helper()
		until := time.Now().Add(4 * time.Second)
		for time.Now().Before(until) && ctx.Err() == nil {
			if check() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", description)
	}
	attachAndInput := func(r Runtime, marker string) {
		t.Helper()
		stream, e := r.Attach(ctx, h, 24, 80)
		if e != nil {
			t.Fatal("attach", e)
		}
		defer func() { _ = stream.Close() }()
		readDone := make(chan struct{})
		go func() { _, _ = io.Copy(io.Discard, stream); close(readDone) }()
		waitFor("one attached client", func() bool {
			clients, e := tmuxCmd(ctx, "list-clients", "-F", "#{client_session}")
			return e == nil && clients == session
		})
		// The actual output marker does not occur literally in the typed command.
		if _, e = stream.Write([]byte("printf 'AO803_%s\\n' '" + marker + "'\r")); e != nil {
			t.Fatal("write", e)
		}
		waitFor("executed marker "+marker, func() bool {
			out, e := r.GetOutput(ctx, h, 80)
			return e == nil && strings.Contains(out, "AO803_"+marker)
		})
		if e = stream.Close(); e != nil {
			t.Fatal("detach", e)
		}
		select {
		case <-readDone:
		case <-time.After(2 * time.Second):
			t.Fatal("attach client did not exit after detach")
		}
		waitFor("zero attached clients", func() bool {
			clients, e := tmuxCmd(ctx, "list-clients", "-F", "#{client_session}")
			return e == nil && clients == ""
		})
	}
	attachAndInput(rt, "FIRST")
	rt2, err := NewWithBackend(nil, filepath.Join(tmp, "running.json"), config.RuntimeBackendNative)
	if err != nil {
		t.Fatal(err)
	}
	if alive, err := rt2.IsAlive(ctx, h); err != nil || !alive {
		t.Fatal("persisted handle recovery", alive, err)
	}
	attachAndInput(rt2, "SECOND")
	server2, ok := rt2.ServerPID(ctx)
	pane2, err := tmuxCmd(ctx, "list-panes", "-s", "-t", "="+session, "-F", "#{pane_pid}")
	if !ok || err != nil || server2 != serverPID || pane2 != panePID {
		t.Fatalf("changed process identity server %d->%d pane %q->%q", serverPID, server2, panePID, pane2)
	}
	if passive, ok := rt2.(ports.PassiveTerminalAttacher); !ok {
		t.Fatal("missing remote passive gate")
	} else if stream, e := passive.AttachPassive(ctx, h); e == nil {
		if stream != nil {
			_ = stream.Close()
		}
		t.Fatal("unprefixed tmux passive attach incorrectly enabled")
	}
	if err = rt2.Destroy(ctx, h); err != nil {
		t.Fatal("destroy", err)
	}
	if alive, e := rt2.IsAlive(ctx, h); alive || (e != nil && !errors.Is(e, ports.ErrRuntimeUnavailable)) {
		t.Fatalf("exact destroy not confirmed: alive=%v err=%v", alive, e)
	}
	if _, e := tmuxCmd(ctx, "has-session", "-t", "="+session); e == nil {
		t.Fatal("tmux still lists the destroyed exact session")
	}
	t.Logf("native tmux: listed %s; repeated attach/input/output/detach preserved server PID %d and pane PID %s; stopped exact session", session, serverPID, panePID)
}
