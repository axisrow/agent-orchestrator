package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
)

const (
	// The request line and the frames that follow share one cap.
	terminalLineLimit = 64 << 10
	// The daemon merges PTY output into frames of up to 256 KiB before base64.
	terminalReadLimit = 4 << 20
	terminalMaxGrid   = 2000
)

var (
	errTerminalRequest     = errors.New("invalid terminal request")
	errTerminalHost        = errors.New("unexpected AO host or API version")
	errTerminalSession     = errors.New("session not found on this host")
	errTerminalTerminated  = errors.New("session is terminated")
	errTerminalMissing     = errors.New("session has no terminal")
	errTerminalUnavailable = errors.New("terminal unavailable")
	errTerminalFrame       = errors.New("invalid terminal frame")
)

// remoteTerminalRequest is the first stdin line. The command takes no
// arguments, so an SSH account can allow it by its exact command line.
type remoteTerminalRequest struct {
	Session    string `json:"session"`
	ExpectHost string `json:"expectHost"`
}

// muxFrame carries the daemon's terminal mux protocol. A frame rebuilt here
// keeps only these fields.
type muxFrame struct {
	Ch    string `json:"ch"`
	ID    string `json:"id,omitempty"`
	Type  string `json:"type"`
	Data  string `json:"data,omitempty"`
	Cols  uint16 `json:"cols,omitempty"`
	Rows  uint16 `json:"rows,omitempty"`
	Force bool   `json:"force,omitempty"`
	Role  string `json:"role,omitempty"`
	Error string `json:"error,omitempty"`
}

type muxConn interface {
	Read(ctx context.Context) (muxFrame, error)
	Write(ctx context.Context, frame muxFrame) error
	Close() error
}

type localRead func(context.Context, string, string, any, any, map[string]string) error

func newRemoteTerminalCommand(c *commandContext) *cobra.Command {
	return &cobra.Command{
		Use: "terminal", Short: "Show one existing session's terminal without accepting input", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in := bufio.NewReaderSize(cmd.InOrStdin(), 4096)
			line, err := in.ReadBytes('\n')
			var request remoteTerminalRequest
			if err != nil || len(line) > terminalLineLimit || json.Unmarshal(bytes.TrimSpace(line), &request) != nil {
				return usageError{errTerminalRequest}
			}
			local := *c
			client := *c.deps.HTTPClient
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			local.deps.HTTPClient = &client
			out := bufio.NewWriterSize(cmd.OutOrStdout(), 64<<10)
			return relayTerminal(cmd.Context(), in, out, request, local.doJSONPathWithHeaders, local.dialTerminalMux)
		},
	}
}

func (c *commandContext) dialTerminalMux(ctx context.Context) (muxConn, error) {
	port, err := c.daemonPort()
	if err != nil {
		return nil, err
	}
	client := *c.deps.HTTPClient
	client.Timeout = 0
	address := fmt.Sprintf("ws://%s:%d/mux", config.LoopbackHost, port)
	conn, _, err := websocket.Dial(ctx, address, &websocket.DialOptions{HTTPClient: &client}) //nolint:bodyclose // the library closes the handshake body itself
	if err != nil {
		return nil, err
	}
	conn.SetReadLimit(terminalReadLimit)
	return websocketMuxConn{conn}, nil
}

type websocketMuxConn struct{ conn *websocket.Conn }

func (w websocketMuxConn) Read(ctx context.Context) (muxFrame, error) {
	kind, data, err := w.conn.Read(ctx)
	if err != nil {
		return muxFrame{}, err
	}
	var frame muxFrame
	if kind != websocket.MessageText {
		return muxFrame{}, errTerminalFrame
	}
	if err := json.Unmarshal(data, &frame); err != nil {
		return muxFrame{}, err
	}
	return frame, nil
}

func (w websocketMuxConn) Write(ctx context.Context, frame muxFrame) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	return w.conn.Write(ctx, websocket.MessageText, data)
}

func (w websocketMuxConn) Close() error {
	return w.conn.Close(websocket.StatusNormalClosure, "terminal relay closed")
}

func validTerminalSession(id string) bool {
	return len(id) <= 128 && sessionIDPattern.MatchString(id)
}

// terminalHandle resolves the caller's target on this daemon. A session maps
// to its runtime handle; when no such session exists, the daemon's standalone
// shell terminals are the other namespace the relay may show — that is where
// the harness auth/onboarding PTYs live (#726). Both are read-only here: the
// relay forwards no input to the pane.
func terminalHandle(ctx context.Context, request remoteTerminalRequest, read localRead) (string, error) {
	if !validTerminalSession(request.Session) {
		return "", errTerminalRequest
	}
	probe := func() (string, error) {
		var identity localIdentity
		if err := read(ctx, http.MethodGet, "/api/v1/identity", nil, &identity, nil); err != nil {
			return "", err
		}
		if identity.APIVersion != 1 || identity.HostID == "" || (request.ExpectHost != "" && identity.HostID != request.ExpectHost) {
			return "", errTerminalHost
		}
		return identity.HostID, nil
	}
	hostID, err := probe()
	if err != nil {
		return "", err
	}
	handle, err := sessionTerminal(ctx, request, read, hostID)
	if errors.Is(err, errTerminalSession) {
		handle, err = shellTerminalHandle(ctx, request, read, hostID)
	}
	if err != nil {
		return "", err
	}
	if _, err := probe(); err != nil {
		return "", err
	}
	return handle, nil
}

// sessionTerminal resolves a live session's terminal handle. The daemon wraps
// the session in the same { session } body `ao session get` reads.
func sessionTerminal(ctx context.Context, request remoteTerminalRequest, read localRead, hostID string) (string, error) {
	var res sessionResponse
	path := "/api/v1/sessions/" + url.PathEscape(request.Session)
	if err := read(ctx, http.MethodGet, path, nil, &res, map[string]string{"X-AO-Expected-Host-ID": hostID}); err != nil {
		return "", fmt.Errorf("%w: %w", errTerminalSession, err)
	}
	session := res.Session
	switch {
	case session.ID != request.Session:
		return "", errTerminalSession
	case session.IsTerminated:
		return "", errTerminalTerminated
	case session.TerminalHandleID == "":
		return "", errTerminalMissing
	}
	return session.TerminalHandleID, nil
}

// shellTerminalHandle resolves a standalone shell terminal by its handle id.
// The harness auth/onboarding flows (#726) create their PTYs in this
// namespace, so a restricted SSH viewer can watch them without the daemon
// ever exposing input: the relay strips data and forwards open/resize/close
// only.
func shellTerminalHandle(ctx context.Context, request remoteTerminalRequest, read localRead, hostID string) (string, error) {
	var list controllers.ListShellTerminalsResponse
	if err := read(ctx, http.MethodGet, "/api/v1/shell-terminals", nil, &list, map[string]string{"X-AO-Expected-Host-ID": hostID}); err != nil {
		return "", fmt.Errorf("%w: %w", errTerminalSession, err)
	}
	for _, terminal := range list.ShellTerminals {
		if terminal.HandleID == request.Session {
			return terminal.HandleID, nil
		}
	}
	return "", errTerminalSession
}

// relayTerminal streams one session's terminal as newline-delimited mux
// frames. Every frame the daemon receives is rebuilt here, so input never
// reaches the session and its runtime handle never leaves this host.
func relayTerminal(ctx context.Context, in io.Reader, out *bufio.Writer, request remoteTerminalRequest, read localRead, dial func(context.Context) (muxConn, error)) error {
	handle, err := terminalHandle(ctx, request, read)
	if err == nil {
		var conn muxConn
		if conn, err = dial(ctx); err == nil {
			defer func() { _ = conn.Close() }()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			go func() {
				defer cancel()
				_ = sendTerminalFrames(ctx, in, conn, request.Session, handle)
			}()
			return writeTerminalFrames(ctx, out, conn, request.Session, handle)
		}
	}
	// The frame names the cause only; the returned error keeps the detail.
	cause := terminalCause(err)
	id := ""
	if validTerminalSession(request.Session) {
		id = request.Session
	}
	_ = writeTerminalFrame(out, muxFrame{Ch: "terminal", ID: id, Type: "error", Error: cause.Error()})
	return fmt.Errorf("%w: %w", cause, err)
}

func terminalCause(err error) error {
	for _, known := range []error{errTerminalRequest, errTerminalHost, errTerminalSession, errTerminalTerminated, errTerminalMissing} {
		if errors.Is(err, known) {
			return known
		}
	}
	return errTerminalUnavailable
}

func writeTerminalFrame(out *bufio.Writer, frame muxFrame) error {
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	if _, err := out.Write(append(data, '\n')); err != nil {
		return err
	}
	return out.Flush()
}

func writeTerminalFrames(ctx context.Context, out *bufio.Writer, conn muxConn, session, handle string) error {
	if err := writeTerminalFrame(out, muxFrame{Ch: "system", Type: "ready"}); err != nil {
		return err
	}
	for {
		frame, err := conn.Read(ctx)
		if err != nil {
			// Anything but the caller hanging up or the daemon closing a healthy
			// stream is a failure the caller must hear about.
			if ctx.Err() == nil && websocket.CloseStatus(err) == -1 {
				return fmt.Errorf("%w: %w", errTerminalUnavailable, err)
			}
			break
		}
		switch frame.Ch {
		case "terminal":
			if frame.ID != "" && frame.ID != handle {
				continue
			}
			frame.ID = session
		case "system":
		default:
			continue
		}
		if err := writeTerminalFrame(out, frame); err != nil {
			return err
		}
		if frame.Type == "exited" || frame.Type == "error" {
			return nil
		}
	}
	return nil
}

func sendTerminalFrames(ctx context.Context, in io.Reader, conn muxConn, session, handle string) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), terminalLineLimit)
	opened := false
	for scanner.Scan() {
		frame, ok := relayClientFrame(scanner.Bytes(), session, handle, &opened)
		if !ok {
			return errTerminalFrame
		}
		if frame == nil {
			continue
		}
		if err := conn.Write(ctx, *frame); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// relayClientFrame rebuilds one caller frame for the daemon. nil keeps the
// stream open without sending anything; false means the frame was malformed.
func relayClientFrame(line []byte, session, handle string, opened *bool) (*muxFrame, bool) {
	var frame muxFrame
	if json.Unmarshal(line, &frame) != nil {
		return nil, false
	}
	if frame.Ch == "system" && frame.Type == "ping" {
		return &muxFrame{Ch: "system", Type: "ping"}, true
	}
	if frame.Ch != "terminal" || frame.ID != session {
		return nil, true
	}
	switch frame.Type {
	case "open":
		if *opened {
			return nil, true
		}
		*opened = true
	case "resize", "close":
		if !*opened {
			return nil, true
		}
	default:
		return nil, true
	}
	frame.ID, frame.Data, frame.Role, frame.Error = handle, "", "", ""
	frame.Cols, frame.Rows = clampGrid(frame.Cols), clampGrid(frame.Rows)
	return &frame, true
}

func clampGrid(n uint16) uint16 {
	if n > terminalMaxGrid {
		return terminalMaxGrid
	}
	return n
}
