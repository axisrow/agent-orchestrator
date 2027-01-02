package runtimeselect

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// directHandlePrefix is persisted as part of the opaque runtime handle.
// Handles written before the direct-host rollout have no prefix and therefore
// remain permanently routed to tmux. The version leaves room for a future host
// protocol migration without guessing from session metadata.
const directHandlePrefix = "ptyhost-v1:"

// DirectHandleID wraps a raw conpty handle id in the persisted ptyhost-v1
// scheme so a hybrid runtime routes it to the direct backend.
func DirectHandleID(id string) string { return directHandlePrefix + id }

// IsDirectHandle reports whether a persisted runtime handle routes to the
// direct PTY host rather than to tmux.
func IsDirectHandle(handleID string) bool { return strings.HasPrefix(handleID, directHandlePrefix) }

// routedBackend captures the capabilities the daemon conditionally consumes.
// Both tmux and the detached PTY host provide them; keeping them on the router
// avoids silently disabling styled-output safety checks or process supervision.
type routedBackend interface {
	Runtime
	ports.StyledTerminalOutputReader
	ports.SupervisedProcessInspector
	ports.ExactSupervisedProcessInspector
	ports.RuntimeProcessRootInspector
	ports.SupervisedProcessRecordInspector
}

type hybridRuntime struct {
	legacy   routedBackend
	direct   routedBackend
	platform string
	backend  config.RuntimeBackend
}

var _ Runtime = (*hybridRuntime)(nil)
var _ ports.RuntimeRestarter = (*hybridRuntime)(nil)
var _ ports.StyledTerminalOutputReader = (*hybridRuntime)(nil)
var _ ports.SupervisedProcessInspector = (*hybridRuntime)(nil)
var _ ports.ExactSupervisedProcessInspector = (*hybridRuntime)(nil)
var _ ports.RuntimeProcessRootInspector = (*hybridRuntime)(nil)
var _ ports.SupervisedProcessRecordInspector = (*hybridRuntime)(nil)

func newHybridRuntime(legacy, direct routedBackend, log *slog.Logger, platform string) *hybridRuntime {
	return newHybridRuntimeWithBackend(legacy, direct, log, platform, config.RuntimeBackendTmux)
}

func newHybridRuntimeWithBackend(legacy, direct routedBackend, log *slog.Logger, platform string, backend config.RuntimeBackend) *hybridRuntime {
	if log == nil {
		log = slog.Default()
	}
	if platform == "" {
		platform = "native"
	}
	log.Debug("terminal backend selected for new sessions", "platform", platform, "backend", backend)
	return &hybridRuntime{legacy: legacy, direct: direct, platform: platform, backend: backend}
}

// RequiresTmuxForNewSessions exposes the actual immutable runtime selection to
// the existing session prerequisite gate. It says nothing about old handles.
func (r *hybridRuntime) RequiresTmuxForNewSessions() bool {
	return r.backend == config.RuntimeBackendTmux
}

// Create selects precisely one explicitly configured backend, even on failure.
// A failed Create can have already applied an external side effect, so trying
// another backend could create a second terminal for the same session.
func (r *hybridRuntime) Create(ctx context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	id := string(cfg.SessionID)
	standalone := domain.ValidStandaloneShellHandle(id)
	// Worker IDs are project-number pairs; shellterm-1 is a legitimate
	// worker. Reject malformed shell identities only with explicit shell
	// capability intent, not from a prefix alone.
	shellIntent := cfg.StandaloneLifetime != "" ||
		((cfg.StartOnAttach || cfg.LazyStyledOutput) && strings.HasPrefix(id, "shellterm-"))
	if IsDirectHandle(id) || (shellIntent && !standalone) {
		return ports.RuntimeHandle{}, fmt.Errorf("invalid runtime session identity %q", id)
	}
	// Standalone/auth shells and native-only launch capabilities are not
	// ordinary workers. Preserve deferred start and the passive native fence.
	if r.backend == config.RuntimeBackendNative || standalone || cfg.StartOnAttach || cfg.StandaloneLifetime != "" || cfg.LazyStyledOutput {
		return r.createDirect(ctx, cfg)
	}
	handle, err := r.legacy.Create(ctx, cfg)
	if err != nil {
		return handle, fmt.Errorf("%s tmux backend (check ao doctor and tmux availability): %w", r.platform, err)
	}
	return handle, nil
}

// directEffectError preserves all effect and cleanup outcomes, but translates
// a possible native handle into the same opaque ID that successful creates
// use. Returning a bare possible handle would route cleanup to tmux.
type directEffectError struct {
	err    error
	effect ports.RuntimeEffectError
}

func (e directEffectError) Error() string { return e.err.Error() }
func (e directEffectError) Unwrap() error { return e.err }
func (e directEffectError) PossibleHandle() ports.RuntimeHandle {
	return directHandle(e.effect.PossibleHandle())
}
func (e directEffectError) EffectOutcome() ports.RuntimeEffectOutcome {
	return e.effect.EffectOutcome()
}
func (e directEffectError) CleanupOutcome() ports.RuntimeCleanupOutcome {
	return e.effect.CleanupOutcome()
}
func directHandle(handle ports.RuntimeHandle) ports.RuntimeHandle {
	if handle.ID != "" {
		handle.ID = DirectHandleID(handle.ID)
	}
	return handle
}
func (r *hybridRuntime) createDirect(ctx context.Context, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	handle, err := r.direct.Create(ctx, cfg)
	if err == nil {
		return directHandle(handle), nil
	}
	wrapped := fmt.Errorf("%s native PTY host: %w", r.platform, err)
	var effect ports.RuntimeEffectError
	if errors.As(err, &effect) {
		return directHandle(handle), directEffectError{err: wrapped, effect: effect}
	}
	return directHandle(handle), wrapped
}

// CreateNativeContextIfAbsent keeps the existing legacy namespace. Unlike
// Create, it never creates a direct host or falls back across backends.
func (r *hybridRuntime) CreateNativeContextIfAbsent(ctx context.Context, ref ports.FencedRuntimeRef, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	if IsDirectHandle(ref.Handle.ID) {
		return ports.RuntimeHandle{}, ports.ErrRuntimeProbeInconclusive
	}
	creator, ok := r.legacy.(ports.NativeContextExclusiveCreator)
	if !ok {
		return ports.RuntimeHandle{}, ports.ErrRuntimeProbeInconclusive
	}
	return creator.CreateNativeContextIfAbsent(ctx, ref, cfg)
}

func (r *hybridRuntime) Destroy(ctx context.Context, handle ports.RuntimeHandle) error {
	backend, raw := r.route(handle)
	return backend.Destroy(ctx, raw)
}

func (r *hybridRuntime) IsAlive(ctx context.Context, handle ports.RuntimeHandle) (bool, error) {
	backend, raw := r.route(handle)
	return backend.IsAlive(ctx, raw)
}

func (r *hybridRuntime) IsChildAlive(ctx context.Context, handle ports.RuntimeHandle) (bool, error) {
	backend, raw := r.route(handle)
	return backend.IsChildAlive(ctx, raw)
}

func (r *hybridRuntime) IsStartedChildAlive(ctx context.Context, handle ports.RuntimeHandle) (bool, error) {
	if !IsDirectHandle(handle.ID) {
		return false, ports.ErrRuntimeProbeInconclusive
	}
	backend, raw := r.route(handle)
	inspector, ok := backend.(ports.RuntimeStartedChildInspector)
	if !ok {
		return false, ports.ErrRuntimeProbeInconclusive
	}
	return inspector.IsStartedChildAlive(ctx, raw)
}

func (r *hybridRuntime) AttachPassive(ctx context.Context, handle ports.RuntimeHandle) (ports.Stream, error) {
	if !IsDirectHandle(handle.ID) {
		return nil, ports.ErrRuntimeProbeInconclusive
	}
	backend, raw := r.route(handle)
	attacher, ok := backend.(ports.PassiveTerminalAttacher)
	if !ok {
		return nil, ports.ErrRuntimeProbeInconclusive
	}
	return attacher.AttachPassive(ctx, raw)
}

func (r *hybridRuntime) IsUnsupervisedReviewerAlive(ctx context.Context, handle ports.RuntimeHandle) (bool, error) {
	backend, raw := r.route(handle)
	if inspector, ok := backend.(interface {
		IsUnsupervisedReviewerAlive(context.Context, ports.RuntimeHandle) (bool, error)
	}); ok {
		return inspector.IsUnsupervisedReviewerAlive(ctx, raw)
	}
	return backend.IsChildAlive(ctx, raw)
}

func (r *hybridRuntime) ProbeFencedRuntime(ctx context.Context, ref ports.FencedRuntimeRef) ports.FencedProbeResult {
	backend, raw := r.route(ref.Handle)
	ref.Handle = raw
	return backend.ProbeFencedRuntime(ctx, ref)
}

func (r *hybridRuntime) Attach(ctx context.Context, handle ports.RuntimeHandle, rows, cols uint16) (ports.Stream, error) {
	backend, raw := r.route(handle)
	return backend.Attach(ctx, raw, rows, cols)
}

func (r *hybridRuntime) Interrupt(ctx context.Context, handle ports.RuntimeHandle) error {
	backend, raw := r.route(handle)
	return backend.Interrupt(ctx, raw)
}

func (r *hybridRuntime) SendInput(ctx context.Context, handle ports.RuntimeHandle, input string) error {
	backend, raw := r.route(handle)
	return backend.SendInput(ctx, raw, input)
}

func (r *hybridRuntime) SendMessage(ctx context.Context, handle ports.RuntimeHandle, message string) error {
	backend, raw := r.route(handle)
	return backend.SendMessage(ctx, raw, message)
}

func (r *hybridRuntime) GetOutput(ctx context.Context, handle ports.RuntimeHandle, lines int) (string, error) {
	backend, raw := r.route(handle)
	return backend.GetOutput(ctx, raw, lines)
}

// ServerPID always asks the legacy (tmux) backend: it's the one shared
// detached server, regardless of which backend owns any given session.
func (r *hybridRuntime) ServerPID(ctx context.Context) (int, bool) {
	return r.legacy.ServerPID(ctx)
}

func (r *hybridRuntime) GetStyledOutput(ctx context.Context, handle ports.RuntimeHandle, lines int) (string, error) {
	backend, raw := r.route(handle)
	return backend.GetStyledOutput(ctx, raw, lines)
}

func (r *hybridRuntime) IsSupervisedProcessAlive(ctx context.Context, handle ports.RuntimeHandle, ref ports.SupervisedProcessRef) (bool, error) {
	backend, raw := r.route(handle)
	ref = normalizeProcessRef(handle, raw, ref)
	return backend.IsSupervisedProcessAlive(ctx, raw, ref)
}

func (r *hybridRuntime) IsExactSupervisedProcessAlive(ctx context.Context, handle ports.RuntimeHandle, ref ports.SupervisedProcessRef) (bool, error) {
	backend, raw := r.route(handle)
	ref = normalizeProcessRef(handle, raw, ref)
	return backend.IsExactSupervisedProcessAlive(ctx, raw, ref)
}

func (r *hybridRuntime) RunningWorkloadCommands(ctx context.Context, handle ports.RuntimeHandle, ref ports.SupervisedProcessRef) (int, error) {
	backend, raw := r.route(handle)
	inspector, ok := backend.(ports.WorkloadCommandInspector)
	if !ok {
		return 0, errors.New("runtime cannot inspect the commands an agent is running")
	}
	return inspector.RunningWorkloadCommands(ctx, raw, normalizeProcessRef(handle, raw, ref))
}

func normalizeProcessRef(handle, raw ports.RuntimeHandle, ref ports.SupervisedProcessRef) ports.SupervisedProcessRef {
	if string(ref.SessionID) == handle.ID && raw.ID != handle.ID {
		ref.SessionID = domain.SessionID(raw.ID)
	}
	return ref
}

func (r *hybridRuntime) HasSupervisedProcessRecord(ctx context.Context, handle ports.RuntimeHandle) (bool, error) {
	backend, raw := r.route(handle)
	return backend.HasSupervisedProcessRecord(ctx, raw)
}

// Restart preserves tmux's in-place restart behavior for every legacy handle.
// Direct hosts currently restart by replacing only their own host and return a
// new handle with the same versioned identity.
func (r *hybridRuntime) Restart(ctx context.Context, handle ports.RuntimeHandle, cfg ports.RuntimeConfig) (ports.RuntimeHandle, error) {
	backend, raw := r.route(handle)
	if backend == r.legacy {
		restarter, ok := r.legacy.(ports.RuntimeRestarter)
		if !ok {
			return ports.RuntimeHandle{}, fmt.Errorf("%s legacy runtime does not support restart", r.platform)
		}
		return restarter.Restart(ctx, raw, cfg)
	}
	if err := r.direct.Destroy(ctx, raw); err != nil {
		return ports.RuntimeHandle{}, err
	}
	// The old handle owns the backend, irrespective of the boot preference.
	return r.createDirect(ctx, cfg)
}

func (r *hybridRuntime) ProcessRootPIDs(ctx context.Context, handle ports.RuntimeHandle) ([]int, error) {
	backend, raw := r.route(handle)
	return backend.ProcessRootPIDs(ctx, raw)
}

func (r *hybridRuntime) route(handle ports.RuntimeHandle) (routedBackend, ports.RuntimeHandle) {
	if IsDirectHandle(handle.ID) {
		handle.ID = strings.TrimPrefix(handle.ID, directHandlePrefix)
		return r.direct, handle
	}
	return r.legacy, handle
}

var _ ports.OwnedRuntimeBirthReader = (*hybridRuntime)(nil)

// ReadOwnedRuntimeBirth routes only an exact direct handle to the optional
// in-memory receipt reader. The legacy namespace has no such proof.
func (r *hybridRuntime) ReadOwnedRuntimeBirth(ctx context.Context, ref ports.FencedRuntimeRef) (ports.OwnedRuntimeBirth, bool) {
	if ctx.Err() != nil || ref.SessionID == "" || ref.Handle.ID != DirectHandleID(string(ref.SessionID)) || ref.Generation == "" {
		return ports.OwnedRuntimeBirth{}, false
	}
	backend, raw := r.route(ref.Handle)
	reader, ok := backend.(ports.OwnedRuntimeBirthReader)
	if !ok {
		return ports.OwnedRuntimeBirth{}, false
	}
	persisted := ref.Handle.ID
	ref.Handle = raw
	receipt, ok := reader.ReadOwnedRuntimeBirth(ctx, ref)
	if !ok || ctx.Err() != nil || !receipt.Scope.Valid() || receipt.SessionID != ref.SessionID || receipt.HandleID != raw.ID ||
		receipt.Generation != ref.Generation || receipt.PID <= 0 || receipt.Address == "" || receipt.Start == "" {
		return ports.OwnedRuntimeBirth{}, false
	}
	receipt.HandleID = persisted
	return receipt, true
}
