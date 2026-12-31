package httpd

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/envelope"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	previewutil "github.com/aoagents/agent-orchestrator/backend/internal/preview"
	sessionmanager "github.com/aoagents/agent-orchestrator/backend/internal/session_manager"
	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
)

// terminalMuxReadLimit caps a single inbound frame. Client→server frames are small
// (keystrokes, resize, control), so a generous 1 MiB is ample headroom while
// still bounding memory per message.
const terminalMuxReadLimit = 1 << 20

// mountTerminalMux registers the long-lived terminal-multiplexing WebSocket at /mux. It
// is intentionally outside the per-request Timeout middleware (the connection is
// long-lived). When mgr is nil the route is not mounted — the daemon simply has
// no terminal surface yet.
func mountTerminalMux(r chi.Router, mgr *terminal.Manager, log *slog.Logger, allowedOrigins []string) {
	if mgr == nil {
		return
	}
	r.Get("/mux", terminalMuxHandler(mgr, log, allowedOrigins))
}

// terminalMuxHandler upgrades the request to a WebSocket and hands the connection to the
// terminal manager. httpd owns only the upgrade and the transport adaptation;
// all stream logic lives in internal/terminal.
func terminalMuxHandler(mgr *terminal.Manager, log *slog.Logger, allowedOrigins []string) http.HandlerFunc {
	allowed := exactAllowedOrigins(allowedOrigins)
	return func(w http.ResponseWriter, r *http.Request) {
		if !terminalMuxRequestAllowed(r, allowed) {
			w.Header().Add("Vary", "Origin")
			w.Header().Add("Vary", "Sec-Fetch-Site")
			envelope.WriteAPIError(w, r, http.StatusForbidden, "forbidden", "ORIGIN_FORBIDDEN", "Origin is not allowed to attach terminals", nil)
			return
		}
		// The explicit exact-origin check above supports app://renderer and the
		// authenticated native mobile Origin, unlike the library's same-host rule.
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			log.Warn("terminal mux: websocket upgrade failed", "err", err)
			return
		}
		c.SetReadLimit(terminalMuxReadLimit)
		mgr.Serve(r.Context(), &terminalMuxConn{c: c})
	}
}

// The internal prefix is blocked on the LAN listener. Ordinary /mux never
// starts an agent, even when passed these headers.
func manualClaudeMux(mgr *terminal.Manager, log *slog.Logger, deps APIDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := domain.SessionID(chi.URLParam(r, "sessionId"))
		gen := r.Header.Get("X-AO-Terminal-Generation")
		action := r.Header.Get("X-AO-Manual-Claude")
		if !localControlRequest(r) || !terminalMuxRequestAllowed(r, nil) ||
			deps.HostID == "" || r.Header.Get("X-AO-Expected-Host-ID") != deps.HostID ||
			gen == "" || (action != "start" && action != "attach") {
			log.Warn("manual Claude Code terminal refused", "reason", "invalid target or caller")
			http.Error(w, "manual terminal refused", http.StatusForbidden)
			return
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		c.SetReadLimit(terminalMuxReadLimit)
		ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
		defer cancel()
		ref, err := deps.OpenManualClaude(ctx, id, gen, action == "start")
		if err != nil || ref.SessionID != id || ref.Handle.ID == "" || !strings.HasPrefix(ref.Generation, domain.ManualClaudeLaunchPrefix) ||
			(action == "attach" && ref.Generation != gen) {
			reason := "Claude Code could not start on this worker"
			var launch *sessionmanager.RelaunchError
			switch {
			case errors.Is(err, ports.ErrAgentBinaryNotFound):
				reason = "Claude Code is not installed on this host"
			case errors.Is(err, ports.ErrAgentAuthRequired):
				reason = "Claude Code authentication required"
			case errors.Is(err, sessionmanager.ErrAgentExited):
				reason = "Claude Code has exited or was replaced"
			case errors.Is(err, sessionmanager.ErrNotResumable), errors.Is(err, sessionmanager.ErrAgentNotExited):
				reason = "Worker changed or unavailable. Refresh the host."
			case errors.Is(err, sessionmanager.ErrInterfaceWorkspaceUnavailable):
				reason = "Worker workspace unavailable"
			case errors.Is(err, context.DeadlineExceeded):
				reason = "Claude Code launch timed out"
			case errors.Is(err, sessionmanager.ErrResumeInProgress), errors.Is(err, sessionmanager.ErrSwitchInProgress):
				reason = "Worker is busy. Refresh the host."
			case errors.As(err, &launch):
				reason = "Claude Code launch failed during " + launch.Step
			}
			log.Warn("manual Claude Code terminal refused", "sessionID", id, "reason", reason)
			_ = wsjson.Write(r.Context(), c, map[string]string{"ch": "terminal", "type": "error", "id": string(id), "error": reason})
			return
		}
		log.Info("manual Claude Code terminal", "action", action, "sessionID", id, "generation", ref.Generation)
		if err := wsjson.Write(ctx, c, map[string]string{"ch": "system", "type": "ready", "generation": ref.Generation}); err != nil {
			return
		}
		mgr.ServeBound(r.Context(), &terminalMuxConn{c: c}, ref)
	}
}

// terminalMuxConn adapts a coder/websocket connection to terminal.wsConn. JSON framing
// uses wsjson (text messages); Ping is a control frame; Close sends a normal
// closure.
type terminalMuxConn struct{ c *websocket.Conn }

func (a *terminalMuxConn) ReadJSON(ctx context.Context, v any) error { return wsjson.Read(ctx, a.c, v) }
func (a *terminalMuxConn) WriteJSON(ctx context.Context, v any) error {
	return wsjson.Write(ctx, a.c, v)
}
func (a *terminalMuxConn) Ping(ctx context.Context) error { return a.c.Ping(ctx) }
func (a *terminalMuxConn) Close(reason string) error {
	return a.c.Close(websocket.StatusNormalClosure, reason)
}

// Terminal attachment grants access to existing PTYs, so loopback/preview page
// origins must never inherit the general API's permissive CORS policy.
func terminalMuxRequestAllowed(r *http.Request, allowed map[string]struct{}) bool {
	if _, ok := previewutil.SessionIDFromHost(r.Host); ok {
		return false
	}
	if _, ok := previewutil.SessionIDFromArtifactHost(r.Host); ok {
		return false
	}
	if _, ok := previewutil.SessionIDFromInlineArtifactHost(r.Host); ok {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return r.Header.Get("Sec-Fetch-Site") == ""
	}
	if len(origins) != 1 || origins[0] == "" {
		return false
	}
	origin := origins[0]
	// Configuration names origins, never URL paths or opaque/wildcard origins.
	u, err := url.Parse(origin)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https" && u.Scheme != "app") || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(origin, " ,\t\r\n") {
		return false
	}
	if _, ok := allowed[origin]; ok {
		return true
	}
	// This compatibility Origin comes from React Native, not a browser grant.
	return origin == "http://localhost" && authenticatedLANBearer(r)
}
