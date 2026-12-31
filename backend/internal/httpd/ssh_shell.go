package httpd

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

// The private SSH wrapper carries one operator-selected handle, never a renderer
// supplied runtime identifier. The daemon still checks its durable ownership and
// live child independently. This endpoint is mounted only on a QA-only daemon,
// and the internal prefix is blocked by the LAN listener.
type sshShellReader interface {
	CanViewSSHShell(context.Context, string) bool
}

func sshShellHandle(r *http.Request, deps APIDeps) string {
	if !localControlRequest(r) || !terminalMuxRequestAllowed(r, nil) ||
		deps.HostID == "" || r.Header.Get("X-AO-Expected-Host-ID") != deps.HostID {
		return ""
	}
	handle := r.Header.Get("X-AO-QA-Shell-Handle")
	svc, ok := deps.ShellTerminals.(sshShellReader)
	if !ok {
		return ""
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	if !svc.CanViewSSHShell(ctx, handle) {
		return ""
	}
	return handle
}

func sshShellProbe(deps APIDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if sshShellHandle(r, deps) == "" {
			http.Error(w, "shell unavailable", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]bool{"available": true})
	}
}

func sshShellMux(mgr *terminal.Manager, deps APIDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		handle := sshShellHandle(r, deps)
		if handle == "" {
			http.Error(w, "shell unavailable", http.StatusForbidden)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		c.SetReadLimit(terminalMuxReadLimit)
		mgr.Serve(r.Context(), &readOnlyShellConn{terminalMuxConn: terminalMuxConn{c: c}, handle: handle})
	}
}

// Reuse the terminal manager, but put a secondary-viewer fence in its transport.
// No input or arbitrary terminal id reaches the manager, even if a local caller
// constructs a malformed or malicious WebSocket frame.
type readOnlyShellConn struct {
	terminalMuxConn
	handle string
	opened bool
}
type sshShellFrame struct {
	Ch   string `json:"ch"`
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
	Role string `json:"role,omitempty"`
	Cols uint16 `json:"cols,omitempty"`
	Rows uint16 `json:"rows,omitempty"`
}

func (c *readOnlyShellConn) ReadJSON(ctx context.Context, v any) error {
	for {
		var frame sshShellFrame
		if err := wsjson.Read(ctx, c.c, &frame); err != nil {
			return err
		}
		var allowed sshShellFrame
		switch {
		case frame.Ch == "system" && frame.Type == "ping":
			allowed = sshShellFrame{Ch: "system", Type: "ping"}
		case frame.Ch == "terminal" && frame.ID == c.handle:
			switch frame.Type {
			case "open":
				if c.opened {
					continue
				}
				c.opened = true
				allowed = sshShellFrame{Ch: "terminal", Type: "open", ID: c.handle, Role: "secondary", Cols: min(frame.Cols, 2000), Rows: min(frame.Rows, 2000)}
			case "resize":
				if !c.opened {
					continue
				}
				allowed = sshShellFrame{Ch: "terminal", Type: "resize", ID: c.handle, Cols: min(frame.Cols, 2000), Rows: min(frame.Rows, 2000)}
			case "close":
				if !c.opened {
					continue
				}
				allowed = sshShellFrame{Ch: "terminal", Type: "close", ID: c.handle}
			default:
				continue
			}
		default:
			continue
		}
		data, err := json.Marshal(allowed)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, v)
	}
}
func (c *readOnlyShellConn) WriteJSON(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	var frame sshShellFrame
	if err = json.Unmarshal(data, &frame); err != nil {
		return err
	}
	if frame.Ch == "system" || (frame.Ch == "terminal" && frame.ID == c.handle) {
		return wsjson.Write(ctx, c.c, json.RawMessage(data))
	}
	return nil
}
