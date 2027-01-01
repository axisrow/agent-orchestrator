package conpty

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestStandaloneShellInputCapturedRuntimeFence(t *testing.T) {
	isolateRegistry(t)
	handle := "shellterm-1234567890abcdef"
	gen := domain.StandaloneShellInputGeneration(handle, "run", time.Unix(100, 0))
	hosts := map[string]*inProcHost{}
	rt := New(Options{Spawner: fakeSpawnerFor(t, hosts, deadPID())})
	rt.pidIsAlive = func(int) bool { return true }
	start := "created-once"
	rt.standaloneStart = func(int) string { return start }
	if _, err := rt.Create(t.Context(), ports.RuntimeConfig{SessionID: domain.SessionID(handle), WorkspacePath: t.TempDir(), Argv: []string{"fixture"}, ExitOnCommandCompletion: true, StandaloneLifetime: gen}); err != nil {
		t.Fatal(err)
	}
	host := hosts[handle]
	defer host.cleanup(t)
	ref := ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: handle}, SessionID: domain.SessionID(handle), Generation: gen}
	if !rt.StartedShellInputAlive(t.Context(), ref) {
		t.Fatal("recorded started lifetime refused")
	}
	bad := ref
	bad.Generation = domain.StandaloneShellInputGeneration(handle, "other", time.Unix(100, 0))
	if rt.StartedShellInputAlive(t.Context(), bad) {
		t.Fatal("wrong generation authorized")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stream, err := rt.AttachStartedShellInput(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	got := make(chan string, 1)
	go func() {
		b := make([]byte, 1)
		_, err := io.ReadFull(host.pty.inR, b)
		if err == nil {
			got <- string(b)
		}
	}()
	if _, err := stream.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	select {
	case value := <-got:
		if value != "x" {
			t.Fatal("incorrect input")
		}
	case <-time.After(time.Second):
		t.Fatal("input not delivered")
	}
	start = "reused-pid"
	if rt.StartedShellInputAlive(ctx, ref) {
		t.Fatal("reused host PID authorized")
	}
	if n, err := stream.Write([]byte("y")); n != 0 || err == nil {
		t.Fatal("stale stream wrote")
	}
	start = "created-once"
	rt.mu.Lock()
	rt.sessions[handle].currentOwner = false
	rt.mu.Unlock()
	if rt.StartedShellInputAlive(ctx, ref) {
		t.Fatal("recovered shell authorized")
	}
	cancel()
	if n, err := stream.Write([]byte("z")); n != 0 || err == nil {
		t.Fatal("disconnected stream wrote")
	}
}
