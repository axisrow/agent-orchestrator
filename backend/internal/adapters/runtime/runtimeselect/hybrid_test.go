package runtimeselect

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type fakeBackend struct {
	createHandle ports.RuntimeHandle
	createErr    error
	calls        []string
	handles      []ports.RuntimeHandle
	processRefs  []ports.SupervisedProcessRef
	childAlive   bool
	childErr     error
}

func (f *fakeBackend) record(call string, handle ports.RuntimeHandle) {
	f.calls = append(f.calls, call)
	f.handles = append(f.handles, handle)
}

func (f *fakeBackend) Create(_ context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	f.calls = append(f.calls, "create:"+string(cfg.SessionID))
	if f.createErr != nil {
		return ports.RuntimeHandle{}, f.createErr
	}
	if f.createHandle.ID != "" {
		return f.createHandle, nil
	}
	return ports.RuntimeHandle{ID: string(cfg.SessionID)}, nil
}

func (f *fakeBackend) Destroy(_ context.Context, handle ports.RuntimeHandle) error {
	f.record("destroy", handle)
	return nil
}

func (f *fakeBackend) GetOutput(_ context.Context, handle ports.RuntimeHandle, _ int) (string, error) {
	f.record("output", handle)
	return "output", nil
}

func (f *fakeBackend) GetStyledOutput(_ context.Context, handle ports.RuntimeHandle, _ int) (string, error) {
	f.record("styled", handle)
	return "styled", nil
}

func (f *fakeBackend) IsAlive(_ context.Context, handle ports.RuntimeHandle) (bool, error) {
	f.record("alive", handle)
	return true, nil
}

func (f *fakeBackend) IsChildAlive(_ context.Context, handle ports.RuntimeHandle) (bool, error) {
	f.record("child", handle)
	return f.childAlive, f.childErr
}

func TestHybridRuntimeRoutesChildLiveness(t *testing.T) {
	for _, prefix := range []string{"", directHandlePrefix} {
		for _, probeErr := range []error{nil, ports.ErrRuntimeProbeInconclusive} {
			legacy, direct := &restartableFakeBackend{}, &fakeBackend{}
			backend := &legacy.fakeBackend
			if prefix != "" {
				backend = direct
			}
			backend.childErr = probeErr
			runtime := newHybridRuntime(legacy, direct, nil, "Linux")
			alive, err := runtime.IsChildAlive(context.Background(), ports.RuntimeHandle{ID: prefix + "shell"})
			if alive || !errors.Is(err, probeErr) {
				t.Fatalf("child status for %q = %v, %v; want false, %v", prefix, alive, err, probeErr)
			}
			if !reflect.DeepEqual(backend.calls, []string{"child"}) || backend.handles[0].ID != "shell" {
				t.Fatalf("child route for %q = %v, %v", prefix, backend.calls, backend.handles)
			}
		}
	}
}

func (f *fakeBackend) ProbeFencedRuntime(_ context.Context, _ ports.FencedRuntimeRef) ports.FencedProbeResult {
	return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonProbeFailed}
}

func (f *fakeBackend) Attach(_ context.Context, handle ports.RuntimeHandle, _, _ uint16) (ports.Stream, error) {
	f.record("attach", handle)
	return fakeStream{}, nil
}

func (f *fakeBackend) Interrupt(_ context.Context, handle ports.RuntimeHandle) error {
	f.record("interrupt", handle)
	return nil
}

func (f *fakeBackend) SendInput(_ context.Context, handle ports.RuntimeHandle, _ string) error {
	f.record("input", handle)
	return nil
}

func (f *fakeBackend) SendMessage(_ context.Context, handle ports.RuntimeHandle, _ string) error {
	f.record("message", handle)
	return nil
}

func (f *fakeBackend) IsSupervisedProcessAlive(_ context.Context, handle ports.RuntimeHandle, ref ports.SupervisedProcessRef) (bool, error) {
	f.record("supervised", handle)
	f.processRefs = append(f.processRefs, ref)
	return true, nil
}

func (f *fakeBackend) IsExactSupervisedProcessAlive(_ context.Context, handle ports.RuntimeHandle, ref ports.SupervisedProcessRef) (bool, error) {
	f.record("exact", handle)
	f.processRefs = append(f.processRefs, ref)
	return true, nil
}

func (f *fakeBackend) HasSupervisedProcessRecord(_ context.Context, handle ports.RuntimeHandle) (bool, error) {
	f.record("supervised-record", handle)
	return true, nil
}

func (f *fakeBackend) ProcessRootPIDs(_ context.Context, handle ports.RuntimeHandle) ([]int, error) {
	f.record("roots", handle)
	return []int{1234}, nil
}

func (f *fakeBackend) ServerPID(_ context.Context) (int, bool) {
	return 0, false
}

type restartableFakeBackend struct{ fakeBackend }

func (f *restartableFakeBackend) Restart(_ context.Context, handle ports.RuntimeHandle, _ ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	f.record("restart", handle)
	return handle, nil
}

type fakeStream struct{}

// exitedPTYHostSpawner models a pty-host that has already exited: its pid is
// reaped and nothing listens on its address.
func exitedPTYHostSpawner(t *testing.T) func(context.Context, string, string, []string, map[string]string, conpty.HostOptions) (string, int, error) {
	t.Helper()
	exited := exec.Command("sleep", "0")
	if err := exited.Run(); err != nil {
		t.Fatalf("reap a pid for the exited host: %v", err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve an address for the exited host: %v", err)
	}
	addr := listener.Addr().String()
	if err := listener.Close(); err != nil {
		t.Fatalf("close the reserved address: %v", err)
	}
	return func(context.Context, string, string, []string, map[string]string, conpty.HostOptions) (string, int, error) {
		return addr, exited.ProcessState.Pid(), nil
	}
}

// TestHybridBareHandleNeverRetiresNativeHost is the offline reproduction of the
// reviewer-handle collision in fork #616. A native pty-host session outlives
// the reviewer that exited in it, the bare handle only reaches tmux, and the
// next create on the same id collides and falls back to tmux. Only the stored,
// prefixed handle retires the exited host.
func TestHybridBareHandleNeverRetiresNativeHost(t *testing.T) {
	direct := conpty.New(conpty.Options{Spawner: exitedPTYHostSpawner(t), RunFilePath: filepath.Join(t.TempDir(), "running.json")})
	legacy := &restartableFakeBackend{}
	var logs bytes.Buffer
	runtime := newHybridRuntimeWithBackend(legacy, direct, slog.New(slog.NewTextHandler(&logs, nil)), "macOS", config.RuntimeBackendNative)
	cfg := ports.RuntimeConfig{SessionID: "review-mer-1", WorkspacePath: t.TempDir(), Argv: []string{"sh"}}
	ctx := context.Background()

	first, err := runtime.Create(ctx, cfg)
	if err != nil {
		t.Fatalf("create the reviewer's native host: %v", err)
	}
	if err := runtime.Destroy(ctx, ports.RuntimeHandle{ID: "review-mer-1"}); err != nil {
		t.Fatalf("destroy through the bare handle: %v", err)
	}
	second, err := runtime.Create(ctx, cfg)
	if err == nil || second.ID != "" || len(legacy.calls) != 1 {
		t.Fatalf("collision must refuse rather than create tmux: %q, %v, %v", second.ID, err, legacy.calls)
	}
	if !strings.Contains(err.Error(), "already exists; destroy before re-creating") {
		t.Fatal(err)
	}

	if err := runtime.Destroy(ctx, first); err != nil {
		t.Fatalf("retire the exited host through its stored handle: %v", err)
	}
	third, err := runtime.Create(ctx, cfg)
	if err != nil {
		t.Fatalf("create after retiring the exited host: %v", err)
	}
	if third.ID != directHandlePrefix+"review-mer-1" {
		t.Fatalf("handle after retiring the exited host = %q, want the native host again", third.ID)
	}
}

func (fakeStream) Read([]byte) (int, error)    { return 0, io.EOF }
func (fakeStream) Write(p []byte) (int, error) { return len(p), nil }
func (fakeStream) Close() error                { return nil }
func (fakeStream) Resize(_, _ uint16) error    { return nil }

func TestHybridRuntimeCreatesDirectHandleWithExplicitOptIn(t *testing.T) {
	legacy, direct := &restartableFakeBackend{}, &fakeBackend{}
	rt := newHybridRuntimeWithBackend(legacy, direct, nil, "macOS", config.RuntimeBackendNative)
	handle, err := rt.Create(t.Context(), ports.RuntimeConfig{SessionID: "session-1"})
	if err != nil || handle.ID != directHandlePrefix+"session-1" || len(legacy.calls) != 0 {
		t.Fatal(handle, err, legacy.calls)
	}
}
func TestHybridRuntimeExplicitNativeFailureNeverFallsBackToTmux(t *testing.T) {
	expected := errors.New("host unavailable")
	legacy, direct := &restartableFakeBackend{}, &fakeBackend{createErr: expected}
	rt := newHybridRuntimeWithBackend(legacy, direct, nil, "Linux", config.RuntimeBackendNative)
	handle, err := rt.Create(t.Context(), ports.RuntimeConfig{SessionID: "session-1"})
	if !errors.Is(err, expected) || handle.ID != "" || len(legacy.calls) != 0 {
		t.Fatal(handle, err, legacy.calls)
	}
}

func TestHybridRuntimeRoutesPersistedLegacyHandlesToTmux(t *testing.T) {
	legacy := &restartableFakeBackend{}
	direct := &fakeBackend{}
	runtime := newHybridRuntime(legacy, direct, nil, "Linux")
	ctx := context.Background()
	handle := ports.RuntimeHandle{ID: "existing-session"}
	ref := ports.SupervisedProcessRef{SessionID: domain.SessionID("existing-session"), LaunchID: "launch-1"}

	_ = runtime.Destroy(ctx, handle)
	_, _ = runtime.IsAlive(ctx, handle)
	stream, _ := runtime.Attach(ctx, handle, 24, 80)
	_ = stream.Close()
	_ = runtime.Interrupt(ctx, handle)
	_ = runtime.SendInput(ctx, handle, "x")
	_ = runtime.SendMessage(ctx, handle, "hello")
	_, _ = runtime.GetOutput(ctx, handle, 10)
	_, _ = runtime.GetStyledOutput(ctx, handle, 10)
	_, _ = runtime.IsSupervisedProcessAlive(ctx, handle, ref)
	_, _ = runtime.IsExactSupervisedProcessAlive(ctx, handle, ref)
	_, _ = runtime.HasSupervisedProcessRecord(ctx, handle)

	wantCalls := []string{"destroy", "alive", "attach", "interrupt", "input", "message", "output", "styled", "supervised", "exact", "supervised-record"}
	if !reflect.DeepEqual(legacy.calls, wantCalls) {
		t.Fatalf("legacy calls = %v, want %v", legacy.calls, wantCalls)
	}
	for _, routed := range legacy.handles {
		if routed != handle {
			t.Fatalf("legacy received handle %q, want %q", routed.ID, handle.ID)
		}
	}
	if len(direct.calls) != 0 {
		t.Fatalf("direct calls = %v, want none", direct.calls)
	}
}

func TestHybridRuntimeRoutesVersionedHandlesToDirectHost(t *testing.T) {
	legacy := &restartableFakeBackend{}
	direct := &fakeBackend{}
	runtime := newHybridRuntime(legacy, direct, nil, "macOS")
	handle := ports.RuntimeHandle{ID: directHandlePrefix + "new-session"}

	if _, err := runtime.GetOutput(context.Background(), handle, 10); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(direct.calls, []string{"output"}) {
		t.Fatalf("direct calls = %v", direct.calls)
	}
	if got := direct.handles[0].ID; got != "new-session" {
		t.Fatalf("direct handle = %q, want stripped session id", got)
	}
	if len(legacy.calls) != 0 {
		t.Fatalf("legacy calls = %v, want none", legacy.calls)
	}
}

func TestHybridRuntimeNormalizesPrefixedSessionInProcessRef(t *testing.T) {
	legacy := &restartableFakeBackend{}
	direct := &fakeBackend{}
	runtime := newHybridRuntime(legacy, direct, nil, "macOS")
	ctx := context.Background()
	handle := ports.RuntimeHandle{ID: directHandlePrefix + "review-mer-1"}
	ref := ports.SupervisedProcessRef{SessionID: domain.SessionID(handle.ID), LaunchID: "launch-1"}

	if alive, err := runtime.IsExactSupervisedProcessAlive(ctx, handle, ref); err != nil || !alive {
		t.Fatalf("IsExactSupervisedProcessAlive = (%v, %v), want (true, nil)", alive, err)
	}
	if alive, err := runtime.IsSupervisedProcessAlive(ctx, handle, ref); err != nil || !alive {
		t.Fatalf("IsSupervisedProcessAlive = (%v, %v), want (true, nil)", alive, err)
	}

	want := ports.SupervisedProcessRef{SessionID: "review-mer-1", LaunchID: "launch-1"}
	if len(direct.processRefs) != 2 || direct.processRefs[0] != want || direct.processRefs[1] != want {
		t.Fatalf("process refs = %+v, want both normalized to %+v", direct.processRefs, want)
	}
	if !reflect.DeepEqual(direct.handles, []ports.RuntimeHandle{{ID: "review-mer-1"}, {ID: "review-mer-1"}}) {
		t.Fatalf("direct handles = %+v, want unprefixed routed handles", direct.handles)
	}
}

func TestHybridRuntimeRestartPreservesBackend(t *testing.T) {
	legacy := &restartableFakeBackend{}
	direct := &fakeBackend{}
	runtime := newHybridRuntime(legacy, direct, nil, "Linux")
	cfg := ports.RuntimeConfig{SessionID: "session-1"}

	legacyHandle, err := runtime.Restart(context.Background(), ports.RuntimeHandle{ID: "session-1"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if legacyHandle.ID != "session-1" {
		t.Fatalf("legacy restart handle = %q", legacyHandle.ID)
	}
	if !reflect.DeepEqual(legacy.calls, []string{"restart"}) || legacy.handles[0].ID != "session-1" {
		t.Fatalf("legacy restart calls = %v, handles = %v", legacy.calls, legacy.handles)
	}

	directHandle, err := runtime.Restart(context.Background(), ports.RuntimeHandle{ID: directHandlePrefix + "session-1"}, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if directHandle.ID != directHandlePrefix+"session-1" {
		t.Fatalf("direct restart handle = %q", directHandle.ID)
	}
	if !reflect.DeepEqual(direct.calls, []string{"destroy", "create:session-1"}) {
		t.Fatalf("direct restart calls = %v", direct.calls)
	}
	if direct.handles[0].ID != "session-1" {
		t.Fatalf("direct destroy handle = %q", direct.handles[0].ID)
	}
}

func TestHybridRuntimeNativeRestartFailureNeverChangesBackend(t *testing.T) {
	expected := errors.New("replacement host unavailable")
	legacy := &restartableFakeBackend{}
	direct := &fakeBackend{createErr: expected}
	rt := newHybridRuntime(legacy, direct, nil, "macOS") // new sessions prefer tmux
	handle, err := rt.Restart(t.Context(), ports.RuntimeHandle{ID: DirectHandleID("session-1")}, ports.RuntimeConfig{SessionID: "session-1"})
	if !errors.Is(err, expected) || handle.ID != "" || len(legacy.calls) != 0 || !reflect.DeepEqual(direct.calls, []string{"destroy", "create:session-1"}) {
		t.Fatal(handle, err, legacy.calls, direct.calls)
	}
}

func (f *fakeBackend) IsStartedChildAlive(_ context.Context, handle ports.RuntimeHandle) (bool, error) {
	f.record("started-child", handle)
	return f.childAlive, f.childErr
}

func (f *fakeBackend) AttachPassive(_ context.Context, handle ports.RuntimeHandle) (ports.Stream, error) {
	f.record("passive-attach", handle)
	return nil, nil
}

func TestHybridRoutesStartedShellChild(t *testing.T) {
	legacy := &fakeBackend{childAlive: true}
	direct := &fakeBackend{childAlive: false}
	rt := newHybridRuntime(legacy, direct, nil, "fixture")
	if got, err := rt.IsStartedChildAlive(t.Context(), ports.RuntimeHandle{ID: DirectHandleID("shellterm-1234567890abcdef")}); err != nil || got {
		t.Fatalf("direct %v %v", got, err)
	}
	if got, err := rt.IsStartedChildAlive(t.Context(), ports.RuntimeHandle{ID: "shellterm-1234567890abcdef"}); err == nil || got {
		t.Fatalf("legacy %v %v", got, err)
	}
	if len(direct.handles) != 1 || direct.handles[0].ID != "shellterm-1234567890abcdef" || len(legacy.handles) != 0 {
		t.Fatal("incorrect routing")
	}
}

func TestHybridPassiveAttachNeverFallsBackToTmux(t *testing.T) {
	legacy, direct := &fakeBackend{}, &fakeBackend{}
	rt := newHybridRuntime(legacy, direct, nil, "fixture")
	if _, err := rt.AttachPassive(t.Context(), ports.RuntimeHandle{ID: "shellterm-1234567890abcdef"}); err == nil {
		t.Fatal("tmux attach allowed")
	}
	if _, err := rt.AttachPassive(t.Context(), ports.RuntimeHandle{ID: DirectHandleID("shellterm-1234567890abcdef")}); err != nil {
		t.Fatal(err)
	}
	if len(legacy.calls) != 0 || len(direct.calls) != 1 || direct.calls[0] != "passive-attach" {
		t.Fatalf("wrong routing: %v %v", legacy.calls, direct.calls)
	}
}

// Regression: a Unix session created without an explicit native opt-in must
// use the existing tmux backend; no second backend can be tried implicitly.
func TestNewUnixSessionDefaultsToTmux(t *testing.T) {
	legacy, direct := &restartableFakeBackend{}, &fakeBackend{}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	rt := newHybridRuntime(legacy, direct, logger, "Linux")
	if !strings.Contains(logs.String(), "platform=Linux backend=tmux") {
		t.Fatalf("default backend selection log = %q", logs.String())
	}
	h, err := rt.Create(t.Context(), ports.RuntimeConfig{SessionID: "session-default"})
	if err != nil || h.ID != "session-default" || !reflect.DeepEqual(legacy.calls, []string{"create:session-default"}) || len(direct.calls) != 0 {
		t.Fatalf("default handle=%q err=%v tmux=%v native=%v", h.ID, err, legacy.calls, direct.calls)
	}
}
func TestDefaultTmuxFailureNeverCreatesNative(t *testing.T) {
	expected := errors.New("tmux absent")
	legacy, direct := &restartableFakeBackend{fakeBackend: fakeBackend{createErr: expected}}, &fakeBackend{}
	rt := newHybridRuntime(legacy, direct, nil, "Linux")
	_, err := rt.Create(t.Context(), ports.RuntimeConfig{SessionID: "session-default"})
	if !errors.Is(err, expected) || len(direct.calls) != 0 {
		t.Fatalf("err=%v native calls=%v", err, direct.calls)
	}
}

type fakeRuntimeEffect struct{ err error }

func (e fakeRuntimeEffect) Error() string { return e.err.Error() }
func (e fakeRuntimeEffect) Unwrap() error { return e.err }
func (e fakeRuntimeEffect) PossibleHandle() ports.RuntimeHandle {
	return ports.RuntimeHandle{ID: "partially-created"}
}
func (e fakeRuntimeEffect) EffectOutcome() ports.RuntimeEffectOutcome {
	return ports.RuntimeEffectPossible
}
func (e fakeRuntimeEffect) CleanupOutcome() ports.RuntimeCleanupOutcome {
	return ports.RuntimeCleanupFailed
}
func TestNativeFailureRetainsPrefixedEffectEvidence(t *testing.T) {
	cause := errors.New("cleanup failed")
	legacy, direct := &fakeBackend{}, &fakeBackend{createErr: fakeRuntimeEffect{err: cause}}
	rt := newHybridRuntimeWithBackend(legacy, direct, nil, "Linux", config.RuntimeBackendNative)
	_, err := rt.Create(t.Context(), ports.RuntimeConfig{SessionID: "partially-created"})
	var effect ports.RuntimeEffectError
	if !errors.As(err, &effect) || !errors.Is(err, cause) || effect.PossibleHandle().ID != DirectHandleID("partially-created") || effect.EffectOutcome() != ports.RuntimeEffectPossible || effect.CleanupOutcome() != ports.RuntimeCleanupFailed || len(legacy.calls) != 0 {
		t.Fatalf("err=%v effect=%+v tmux=%v", err, effect, legacy.calls)
	}
	if err := rt.Destroy(t.Context(), effect.PossibleHandle()); err != nil || len(legacy.calls) != 0 || direct.handles[len(direct.handles)-1].ID != "partially-created" {
		t.Fatal(err, legacy.calls, direct.handles)
	}
}
func TestNativePreferenceDoesNotMigrateLegacyRestart(t *testing.T) {
	legacy, direct := &restartableFakeBackend{}, &fakeBackend{}
	rt := newHybridRuntimeWithBackend(legacy, direct, nil, "Linux", config.RuntimeBackendNative)
	h, err := rt.Restart(t.Context(), ports.RuntimeHandle{ID: "existing-tmux"}, ports.RuntimeConfig{SessionID: "existing-tmux"})
	if err != nil || h.ID != "existing-tmux" || !reflect.DeepEqual(legacy.calls, []string{"restart"}) || len(direct.calls) != 0 {
		t.Fatal(h, err, legacy.calls, direct.calls)
	}
}

func TestDefaultTmuxPreservesNativeShellCapabilities(t *testing.T) {
	for _, cfg := range []ports.RuntimeConfig{
		{SessionID: "shellterm-1234567890abcdef", LazyStyledOutput: true},
		{SessionID: "auth-shell", StartOnAttach: true},
		{SessionID: "shellterm-1234567890abcdef", ExitOnCommandCompletion: true, StandaloneLifetime: "shell-input-" + strings.Repeat("a", 64)},
	} {
		legacy, direct := &fakeBackend{}, &fakeBackend{}
		rt := newHybridRuntime(legacy, direct, nil, "Linux")
		h, err := rt.Create(t.Context(), cfg)
		id := string(cfg.SessionID)
		if err != nil || h.ID != DirectHandleID(id) || len(legacy.calls) != 0 || !reflect.DeepEqual(direct.calls, []string{"create:" + id}) {
			t.Fatalf("native capability handle=%q err=%v tmux=%v native=%v", h.ID, err, legacy.calls, direct.calls)
		}
		if _, err := rt.AttachPassive(t.Context(), h); err != nil || len(legacy.calls) != 0 || !reflect.DeepEqual(direct.calls, []string{"create:" + id, "passive-attach"}) || direct.handles[0].ID != id {
			t.Fatalf("native passive route err=%v tmux=%v native=%v", err, legacy.calls, direct.calls)
		}
	}
}

func TestDefaultTmuxRejectsMalformedShellIdentityWithoutFallback(t *testing.T) {
	for _, cfg := range []ports.RuntimeConfig{
		{SessionID: "shellterm-not-a-handle", LazyStyledOutput: true},
		{SessionID: "shellterm-not-a-handle", StartOnAttach: true},
		{SessionID: "worker-1", StandaloneLifetime: "shell-input-" + strings.Repeat("a", 64)},
		{SessionID: "ptyhost-v1:shellterm-1234567890abcdef"},
	} {
		legacy, direct := &fakeBackend{}, &fakeBackend{}
		rt := newHybridRuntime(legacy, direct, nil, "Linux")
		h, err := rt.Create(t.Context(), cfg)
		if err == nil || h.ID != "" || len(legacy.calls) != 0 || len(direct.calls) != 0 {
			t.Fatal(h, err, legacy.calls, direct.calls)
		}
	}
	cause := errors.New("native unavailable")
	legacy, direct := &fakeBackend{}, &fakeBackend{createErr: cause}
	rt := newHybridRuntime(legacy, direct, nil, "Linux")
	_, err := rt.Create(t.Context(), ports.RuntimeConfig{SessionID: "shellterm-1234567890abcdef"})
	if !errors.Is(err, cause) || len(legacy.calls) != 0 {
		t.Fatal(err, legacy.calls)
	}
}

func TestDefaultTmuxWorkerRetainsOrdinaryAttachRoute(t *testing.T) {
	for _, id := range []domain.SessionID{"worker-1", "shellterm-1"} {
		legacy, direct := &fakeBackend{}, &fakeBackend{}
		rt := newHybridRuntime(legacy, direct, nil, "Linux")
		h, err := rt.Create(t.Context(), ports.RuntimeConfig{SessionID: id})
		if err != nil {
			t.Fatal(err)
		}
		stream, err := rt.Attach(t.Context(), h, 24, 80)
		if err != nil {
			t.Fatal(err)
		}
		_ = stream.Close()
		if !reflect.DeepEqual(legacy.calls, []string{"create:" + string(id), "attach"}) || len(direct.calls) != 0 || legacy.handles[0].ID != h.ID {
			t.Fatalf("ordinary worker attach changed backend: %v %v", legacy.calls, direct.calls)
		}
	}
}
