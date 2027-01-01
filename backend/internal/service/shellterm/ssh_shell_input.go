package shellterm

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func (s *Service) sshShellInputRef(ctx context.Context, handle string) (ports.FencedRuntimeRef, ports.StartedShellInputRuntime, bool) {
	if !domain.ValidStandaloneShellHandle(handle) {
		return ports.FencedRuntimeRef{}, nil, false
	}
	rec, found, err := s.store.SelectShellTerminalByHandleID(ctx, handle)
	if err != nil || !found || rec.HandleID != handle || rec.Transient || rec.ProjectID != "" || rec.SessionID != "" || rec.AppRunID != s.appRunID {
		return ports.FencedRuntimeRef{}, nil, false
	}
	generation := domain.StandaloneShellInputGeneration(handle, rec.AppRunID, rec.CreatedAt)
	runtime, ok := s.runtime.(ports.StartedShellInputRuntime)
	ref := ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: handle}, SessionID: domain.SessionID(handle), Generation: generation}
	if !ok || generation == "" || !runtime.StartedShellInputAlive(ctx, ref) {
		return ports.FencedRuntimeRef{}, nil, false
	}
	return ref, runtime, true
}

// SSHShellInputGeneration advertises only an already-started ordinary shell
// with matching durable row and runtime-recorded lifetime. Old shells remain
// available through the independent read-only path.
func (s *Service) SSHShellInputGeneration(ctx context.Context, handle string) string {
	ref, _, ok := s.sshShellInputRef(ctx, handle)
	if !ok {
		return ""
	}
	return ref.Generation
}

// SSHShellInputAlive checks the exact persisted ordinary shell and its live runtime lifetime.
func (s *Service) SSHShellInputAlive(ctx context.Context, ref ports.FencedRuntimeRef) bool {
	actual, _, ok := s.sshShellInputRef(ctx, ref.Handle.ID)
	return ok && actual == ref
}

// AttachSSHShellInput attaches the exact existing shell and revalidates its lifetime.
func (s *Service) AttachSSHShellInput(ctx context.Context, ref ports.FencedRuntimeRef) (ports.Stream, error) {
	actual, runtime, ok := s.sshShellInputRef(ctx, ref.Handle.ID)
	if !ok || actual != ref {
		return nil, ports.ErrRuntimeProbeInconclusive
	}
	stream, err := runtime.AttachStartedShellInput(ctx, ref)
	if err != nil {
		return nil, err
	}
	if !s.SSHShellInputAlive(ctx, ref) {
		_ = stream.Close()
		return nil, ports.ErrRuntimeProbeInconclusive
	}
	return stream, nil
}
