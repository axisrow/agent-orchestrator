package conpty

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.StartedShellInputRuntime = (*Runtime)(nil)

// Only a directly owned descriptor with the exact nonempty recorded lifetime
// can qualify. Recovered/legacy/unresolved descriptors remain view-only.
func (r *Runtime) startedShellInputSession(ctx context.Context, ref ports.FencedRuntimeRef) *hostSession {
	if !domain.ValidStandaloneShellHandle(ref.Handle.ID) || string(ref.SessionID) != ref.Handle.ID || !domain.ValidStandaloneShellInputGeneration(ref.Generation) {
		return nil
	}
	sess, err := r.resolveWithEvidence(ctx, ref.Handle.ID)
	if err != nil || sess == nil || !sess.currentOwner || sess.launchID != ref.Generation || sess.addr == "" || sess.addr == unresolvedHostAddress || sess.pid <= 0 || !r.pidIsAlive(sess.pid) || sess.standaloneHostStart == "" || r.standaloneStart == nil || r.standaloneStart(sess.pid) != sess.standaloneHostStart {
		return nil
	}
	status, hostAlive, err := clientStatusContext(ctx, sess.addr)
	if err != nil || !hostAlive || !status.Alive || status.PID <= 0 || ctx.Err() != nil {
		return nil
	}
	r.mu.Lock()
	current := r.sessions[ref.Handle.ID]
	r.mu.Unlock()
	if current != sess {
		return nil
	}
	return sess
}

// StartedShellInputAlive verifies the exact currently owned, already-started standalone shell lifetime.
func (r *Runtime) StartedShellInputAlive(ctx context.Context, ref ports.FencedRuntimeRef) bool {
	return r.startedShellInputSession(ctx, ref) != nil
}

// AttachStartedShellInput binds a zero-grid stream to the exact already-started shell.
func (r *Runtime) AttachStartedShellInput(ctx context.Context, ref ports.FencedRuntimeRef) (ports.Stream, error) {
	sess := r.startedShellInputSession(ctx, ref)
	if sess == nil {
		return nil, ports.ErrRuntimeProbeInconclusive
	}
	// Zero grid preserves the existing human shell display. This descriptor is
	// already started; the captured connection cannot be rerouted by name.
	stream, err := r.attachCaptured(ctx, ref.Handle, sess, 0, 0)
	if err != nil {
		return nil, err
	}
	if r.startedShellInputSession(ctx, ref) != sess {
		_ = stream.Close()
		return nil, ports.ErrRuntimeProbeInconclusive
	}
	return shellInputStream{Stream: stream, valid: func() bool { return ctx.Err() == nil && r.startedShellInputSession(ctx, ref) == sess }}, nil
}

type shellInputStream struct {
	ports.Stream
	valid func() bool
}

func (s shellInputStream) Write(p []byte) (int, error) {
	if !s.valid() {
		return 0, ports.ErrRuntimeProbeInconclusive
	}
	return s.Stream.Write(p)
}

func (shellInputStream) Resize(uint16, uint16) error { return nil }
