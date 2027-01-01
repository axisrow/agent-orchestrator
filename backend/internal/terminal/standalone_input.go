package terminal

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// ServeRevocableStandalone shares the existing mux, queue cancellation and
// write fence. A separate exact shell source is mandatory: generic runtime
// Attach, worker grants, reattachment and grid mutation do not participate.
func (m *Manager) ServeRevocableStandalone(ctx context.Context, conn wsConn, ref ports.FencedRuntimeRef, valid func(context.Context) bool, attach func(context.Context) (ports.Stream, error)) {
	if !domain.ValidStandaloneShellHandle(ref.Handle.ID) || string(ref.SessionID) != ref.Handle.ID || !domain.ValidStandaloneShellInputGeneration(ref.Generation) || valid == nil || attach == nil {
		return
	}
	m.serve(ctx, conn, ref, "", true, standaloneInputSource{ref: ref, valid: valid, attach: attach})
}

type standaloneInputSource struct {
	ref    ports.FencedRuntimeRef
	valid  func(context.Context) bool
	attach func(context.Context) (ports.Stream, error)
}

func (s standaloneInputSource) IsAlive(ctx context.Context, h ports.RuntimeHandle) (bool, error) {
	if h != s.ref.Handle || !s.valid(ctx) {
		return false, ports.ErrRuntimeProbeInconclusive
	}
	return true, nil
}
func (s standaloneInputSource) Attach(ctx context.Context, h ports.RuntimeHandle, _, _ uint16) (ports.Stream, error) {
	if h != s.ref.Handle || !s.valid(ctx) {
		return nil, ports.ErrRuntimeProbeInconclusive
	}
	stream, err := s.attach(ctx)
	if err != nil {
		return nil, err
	}
	if stream == nil {
		return nil, ports.ErrRuntimeProbeInconclusive
	}
	return standaloneNoResize{Stream: stream}, nil
}
func (s standaloneInputSource) ProbeFencedRuntime(ctx context.Context, ref ports.FencedRuntimeRef) ports.FencedProbeResult {
	if ref == s.ref && s.valid(ctx) {
		return ports.FencedProbeResult{Liveness: ports.FencedAlive, Reason: ports.FencedReasonExactMatch}
	}
	return ports.FencedProbeResult{Liveness: ports.FencedUnknown, Reason: ports.FencedReasonGenerationMismatch}
}

// No keystroke is accepted into the pending-input queue before the actual
// started-shell attachment is open and ready. Revocation still cancels any
// later write waiting on the shared input fence.
func standaloneInputReady(a *attachment) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return !a.closed && !a.exited && a.opened && a.pty != nil && a.inputReady && a.inputAllowed()
}

type standaloneNoResize struct{ ports.Stream }

func (standaloneNoResize) Resize(uint16, uint16) error { return nil }
