// observe.go - read-only pty-host observation for a caller that runs outside
// the daemon and must not change AO state. Observe sends only status-style
// requests (MsgStatusReq, then MsgGetStyledOutputReq), so the host answers
// without registering the connection as a viewer: no scrollback replay, no
// resize, no input.

package conpty

import (
	"context"
	"fmt"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// HostView is what Observe learned from one pty-host. Each false flag is
// explained by Err.
type HostView struct {
	// Reachable is true when the host answered a status request.
	Reachable bool
	// Refused is true when nothing listens at the address: the host is gone.
	Refused bool
	// ChildAlive reports whether the command the host runs is still running.
	ChildAlive bool
	// Screen is the rendered viewport tail. Valid only when ScreenRead is true.
	Screen string
	// ScreenRead is false when the viewport could not be read.
	ScreenRead bool
	// ScreenTimeout is true when ScreenRead is false because the host never
	// answered in time.
	ScreenTimeout bool
	// Err is the transport error behind a false Reachable or ScreenRead. It is
	// ports.ErrStyledTerminalOutputUnavailable when the host is too old to
	// render its screen.
	Err error
}

// Observe probes the pty-host at addr and reads the tail of its rendered
// viewport. It never consults or rewrites the recovery registry, so it is safe
// for a process other than the daemon that owns the host.
func Observe(ctx context.Context, addr string, lines int) HostView {
	var view HostView
	status, reachable, err := clientStatusContext(ctx, addr)
	view.Reachable, view.ChildAlive, view.Err = reachable, status.Alive, err
	if !reachable {
		// clientStatusContext reports a refused dial as gone without an error
		// and any other failure as a transient error.
		view.Refused = err == nil && ctx.Err() == nil
		return view
	}
	if status.ProtocolVersion < conPTYStyledOutputProtocolVersion {
		view.Err = fmt.Errorf("%w: pty-host protocol version %d", ports.ErrStyledTerminalOutputUnavailable, status.ProtocolVersion)
		return view
	}
	view.Screen, view.Err = clientReadOutputStrict(ctx, addr, lines, MsgGetStyledOutputReq, MsgGetStyledOutputRes)
	view.ScreenRead, view.ScreenTimeout = view.Err == nil, isTimeout(view.Err)
	return view
}
