// Package runtimeselect picks the correct runtime backend by platform. Windows
// uses ConPTY, while macOS and Linux default new workers to tmux and support
// an explicit native PTY host opt-in. Standalone/native-only shell capabilities
// remain native; existing handles always keep their backend.
package runtimeselect

import (
	"context"
	"log/slog"
	"runtime"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/tmux"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// Runtime is the union interface that every selected runtime satisfies.
// It extends ports.Runtime (Create/Destroy/IsAlive) with the additional methods
// the daemon wires directly, including ports.Attacher (Attach) so the terminal
// layer can open a Stream against the selected runtime.
type Runtime interface {
	ports.Runtime // Create, Destroy, IsAlive
	ports.RuntimeChildInspector
	ports.RuntimeProcessRootInspector
	ports.FencedRuntimeProber
	ports.ExactSupervisedProcessInspector
	ports.SupervisedProcessRecordInspector
	ports.Attacher
	Interrupt(ctx context.Context, handle ports.RuntimeHandle) error
	SendInput(ctx context.Context, handle ports.RuntimeHandle, input string) error
	SendMessage(ctx context.Context, handle ports.RuntimeHandle, message string) error
	GetOutput(ctx context.Context, handle ports.RuntimeHandle, lines int) (string, error)
	// ServerPID names AO's own detached session-host process, where the
	// backend has one (tmux). Zero, false where it does not (ConPTY).
	ServerPID(ctx context.Context) (int, bool)
}

// Compile-time assertions: both concrete adapters must implement the union
// interface.
var _ Runtime = (*tmux.Runtime)(nil)
var _ Runtime = (*conpty.Runtime)(nil)

// New returns the default platform runtime. Daemon wiring uses NewWithBackend
// to honor the boot-time configuration.
func New(log *slog.Logger, runFilePath string) Runtime {
	rt, _ := NewWithBackend(log, runFilePath, "") // the zero/default choice is valid on every platform
	return rt
}

// NewWithBackend returns a runtime configured for new sessions. Its existing
// handle routes never change when the operator changes the default at reboot.
func NewWithBackend(log *slog.Logger, runFilePath string, requested config.RuntimeBackend) (Runtime, error) {
	return newForPlatform(log, runFilePath, runtime.GOOS, requested)
}

func newForPlatform(log *slog.Logger, runFilePath, goos string, requested config.RuntimeBackend) (Runtime, error) {
	backend, err := config.ResolveRuntimeBackend(goos, requested)
	if err != nil {
		return nil, err
	}
	switch goos {
	case "windows":
		return conpty.New(conpty.Options{RunFilePath: runFilePath}), nil
	case "darwin", "linux":
		platform := "Linux"
		if goos == "darwin" {
			platform = "macOS"
		}
		return newHybridRuntimeWithBackend(tmux.New(tmux.Options{}), conpty.New(conpty.Options{RunFilePath: runFilePath}), log, platform, backend), nil
	default:
		return tmux.New(tmux.Options{}), nil
	}
}
