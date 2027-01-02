package shellterm

import (
	"context"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type shellInputRuntimeFixture struct {
	*fakeShellRuntime
	generation string
	started    bool
}

func (f *shellInputRuntimeFixture) Create(ctx context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	f.generation = cfg.StandaloneLifetime
	return f.fakeShellRuntime.Create(ctx, cfg)
}
func (f *shellInputRuntimeFixture) StartedShellInputAlive(_ context.Context, ref ports.FencedRuntimeRef) bool {
	return f.started && f.generation != "" && f.generation == ref.Generation && f.aliveByHandle[ref.Handle.ID]
}
func (f *shellInputRuntimeFixture) AttachStartedShellInput(context.Context, ports.FencedRuntimeRef) (ports.Stream, error) {
	return nil, ports.ErrRuntimeProbeInconclusive
}

func TestSSHShellInputLifetimeAtOrdinaryCreate(t *testing.T) {
	handle := "shellterm-1234567890abcdef"
	fixed := time.Unix(100, 1234).UTC()
	rt := &shellInputRuntimeFixture{fakeShellRuntime: newFakeShellRuntime(), started: true}
	st := &fakeShellTerminalStore{}
	svc := NewService(rt, st, nil, nil, t.TempDir(), "run-A", nil)
	svc.now = func() time.Time { return fixed }
	if _, err := svc.openTerminal(t.Context(), openTerminalConfig{handleID: handle, argv: []string{"fixture"}, env: map[string]string{}, workingDir: t.TempDir(), title: "ordinary"}); err != nil {
		t.Fatal(err)
	}
	gen := domain.StandaloneShellInputGeneration(handle, "run-A", fixed)
	if rt.generation != gen || rt.created[0].Env["AO_RUNTIME_LAUNCH_ID"] != "" || svc.SSHShellInputGeneration(t.Context(), handle) != gen {
		t.Fatal("ordinary shell lifetime not bound or worker env leaked")
	}
	ref := ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: handle}, SessionID: domain.SessionID(handle), Generation: gen}
	if !svc.SSHShellInputAlive(t.Context(), ref) {
		t.Fatal("exact binding refused")
	}
	for _, mutate := range []func(*ShellTerminalRecord){func(r *ShellTerminalRecord) { r.CreatedAt = r.CreatedAt.Add(time.Nanosecond) }, func(r *ShellTerminalRecord) { r.AppRunID = "old" }, func(r *ShellTerminalRecord) { r.Transient = true }, func(r *ShellTerminalRecord) { r.ProjectID = "p" }, func(r *ShellTerminalRecord) { r.SessionID = "worker" }} {
		old := st.records[0]
		mutate(&st.records[0])
		if svc.SSHShellInputGeneration(t.Context(), handle) != "" || svc.SSHShellInputAlive(t.Context(), ref) {
			t.Fatal("changed or ineligible row retained input")
		}
		st.records[0] = old
	}
	rt.started = false
	if svc.SSHShellInputGeneration(t.Context(), handle) != "" {
		t.Fatal("unstarted shell advertised input")
	}
	rt.started = true
	rt.generation = ""
	if svc.SSHShellInputGeneration(t.Context(), handle) != "" {
		t.Fatal("legacy shell advertised input")
	}
	if len(rt.destroyed) != 0 || len(rt.created) != 1 {
		t.Fatal("validation changed runtime")
	}
}
