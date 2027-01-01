package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/coder/websocket"
	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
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
	errTerminalExited      = errors.New("agent process exited; session is preserved")
	errTerminalMissing     = errors.New("session has no terminal")
	errTerminalUnavailable = errors.New("terminal unavailable")
	errTerminalFrame       = errors.New("invalid terminal frame")
)

// remoteTerminalRequest is the first stdin line. The command takes no
// arguments, so an SSH account can allow it by its exact command line.
type remoteTerminalRequest struct {
	Session     string                  `json:"session"`
	Shell       string                  `json:"shell,omitempty"`
	ExpectHost  string                  `json:"expectHost"`
	Manual      *manualClaudeTarget     `json:"manual,omitempty"`
	Interactive *remoteInputTarget      `json:"interactive,omitempty"`
	ShellInput  *remoteShellInputTarget `json:"shellInput,omitempty"`
}

// Distinct standalone input request carries only the verified public alias and
// non-secret generation, never a runtime handle or arbitrary shell path.
type remoteShellInputTarget struct {
	Shell      string `json:"shell"`
	Generation string `json:"generation"`
}

// A manual request omits Session so a legacy read-only relay rejects it.
type manualClaudeTarget struct {
	Worker     string `json:"worker"`
	Generation string `json:"generation"`
	Start      bool   `json:"start"`
}

// muxFrame carries the daemon's terminal mux protocol. A frame rebuilt here
// keeps only these fields.
type muxFrame struct {
	Ch         string `json:"ch"`
	ID         string `json:"id,omitempty"`
	Type       string `json:"type"`
	Data       string `json:"data,omitempty"`
	Cols       uint16 `json:"cols,omitempty"`
	Rows       uint16 `json:"rows,omitempty"`
	Force      bool   `json:"force,omitempty"`
	Role       string `json:"role,omitempty"`
	Error      string `json:"error,omitempty"`
	Generation string `json:"generation,omitempty"`
}

type muxConn interface {
	Read(ctx context.Context) (muxFrame, error)
	Write(ctx context.Context, frame muxFrame) error
	Close() error
}

type localRead func(context.Context, string, string, any, any, map[string]string) error

func newRemoteTerminalCommand(c *commandContext) *cobra.Command {
	return &cobra.Command{
		Use: "terminal", Short: "View a session terminal or open an explicitly enabled manual QA worker", Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			in := bufio.NewReaderSize(cmd.InOrStdin(), terminalLineLimit)
			line, err := in.ReadSlice('\n')
			var request remoteTerminalRequest
			if err != nil || len(line) > terminalLineLimit || json.Unmarshal(bytes.TrimSpace(line), &request) != nil {
				return usageError{errTerminalRequest}
			}
			local := *c
			client := *c.deps.HTTPClient
			client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			local.deps.HTTPClient = &client
			out := bufio.NewWriterSize(cmd.OutOrStdout(), 64<<10)
			return relayTerminal(cmd.Context(), in, out, request, local.doJSONPathWithHeaders, func(ctx context.Context) (muxConn, error) {
				return local.dialTerminalMux(ctx, request)
			})
		},
	}
}

func (c *commandContext) dialTerminalMux(ctx context.Context, request remoteTerminalRequest) (muxConn, error) {
	port, err := c.daemonPort()
	if err != nil {
		return nil, err
	}
	client := *c.deps.HTTPClient
	client.Timeout = 0
	address := fmt.Sprintf("ws://%s:%d/mux", config.LoopbackHost, port)
	opts := &websocket.DialOptions{HTTPClient: &client, HTTPHeader: make(http.Header)}
	if request.Shell != "" {
		address = fmt.Sprintf("ws://%s:%d/internal/ssh-shell/mux", config.LoopbackHost, port)
		for k, v := range sshShellHeaders(request.ExpectHost) {
			opts.HTTPHeader.Set(k, v)
		}
	}
	if target := request.ShellInput; target != nil {
		address = fmt.Sprintf("ws://%s:%d/internal/ssh-shell/input-mux", config.LoopbackHost, port)
		for k, v := range sshShellHeaders(request.ExpectHost) {
			opts.HTTPHeader.Set(k, v)
		}
		opts.HTTPHeader.Set("X-AO-Shell-Generation", target.Generation)
	}
	if target := request.Interactive; target != nil {
		address = fmt.Sprintf("ws://%s:%d/internal/ssh-input/%s/mux", config.LoopbackHost, port, url.PathEscape(target.Session))
		opts.HTTPHeader.Set("X-AO-Terminal-Generation", target.Generation)
		opts.HTTPHeader.Set("X-AO-Input-Grant-ID", target.GrantID)
		opts.HTTPHeader.Set("X-AO-Expected-Host-ID", request.ExpectHost)
	}
	if target := request.Manual; target != nil {
		address = fmt.Sprintf("ws://%s:%d/internal/manual-claude/%s/mux", config.LoopbackHost, port, url.PathEscape(target.Worker))
		action := "attach"
		if target.Start {
			action = "start"
		}
		opts.HTTPHeader.Set("X-AO-Manual-Claude", action)
		opts.HTTPHeader.Set("X-AO-Terminal-Generation", target.Generation)
		opts.HTTPHeader.Set("X-AO-Expected-Host-ID", request.ExpectHost)
	}
	conn, _, err := websocket.Dial(ctx, address, opts) //nolint:bodyclose // the library closes the handshake body itself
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

// terminalHandle resolves the caller's session on this daemon. Only the daemon
// maps a session to its runtime handle, and only a live session has one to show.
func terminalHandle(ctx context.Context, request remoteTerminalRequest, read localRead) (string, error) {
	if target := request.ShellInput; target != nil {
		if request.Shell != "" || request.Manual != nil || request.Interactive != nil || request.ExpectHost == "" || request.Session != target.Shell || target.Shell != sshShellAlias(request.ExpectHost) || !domain.ValidStandaloneShellInputGeneration(target.Generation) {
			return "", errTerminalRequest
		}
		shell := sshShellSnapshot(ctx, request.ExpectHost, read)
		if shell == nil || shell.ID != target.Shell || shell.InputGeneration != target.Generation {
			return "", errTerminalUnavailable
		}
		return os.Getenv("AO_QA_SHELL_HANDLE"), nil
	}
	if request.Shell != "" {
		if request.Shell != sshShellAlias(request.ExpectHost) || request.Session != request.Shell || request.Manual != nil || request.Interactive != nil || request.ShellInput != nil || request.ExpectHost == "" {
			return "", errTerminalRequest
		}
		if !sshShellAvailable(ctx, request.ExpectHost, read) {
			return "", errTerminalUnavailable
		}
		return os.Getenv("AO_QA_SHELL_HANDLE"), nil
	}
	if !validTerminalSession(request.Session) {
		return "", errTerminalRequest
	}
	if target := request.Interactive; target != nil && (request.Manual != nil || request.ExpectHost == "" || target.Session != request.Session || !validTerminalSession(target.Generation) || !validTerminalSession(target.GrantID)) {
		return "", errTerminalRequest
	}
	if target := request.Manual; target != nil && (request.ExpectHost == "" || target.Worker != request.Session ||
		(target.Worker != os.Getenv("AO_QA_CLAUDE_WORKER") && os.Getenv("AO_QA_CLAUDE_PROJECT") == "") || !validTerminalSession(target.Generation)) {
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
	if request.Manual != nil && request.Manual.Worker == os.Getenv("AO_QA_CLAUDE_WORKER") {
		// The scoped daemon mux checks the exact generation before launching
		// or attaching. It accepts only the worker alias, never a caller handle.
		return request.Session, nil
	}
	// The daemon wraps the session in the same { session } body `ao session get` reads.
	var res struct {
		Session struct {
			sessionDTO
			Generation string `json:"terminalGeneration"`
			Mode       string `json:"mode"`
		} `json:"session"`
	}
	path := "/api/v1/sessions/" + url.PathEscape(request.Session)
	if err := read(ctx, http.MethodGet, path, nil, &res, map[string]string{"X-AO-Expected-Host-ID": hostID}); err != nil {
		return "", fmt.Errorf("%w: %w", errTerminalSession, err)
	}
	session := res.Session
	if target := request.Interactive; target != nil {
		if session.ID != request.Session || session.Kind != "worker" || session.Mode != "tui" || session.IsTerminated || session.ReviewOnly || session.Activity.State == "exited" || session.Generation != target.Generation || session.TerminalHandleID == "" || strings.HasPrefix(session.Generation, domain.ManualClaudeLaunchPrefix) {
			return "", errTerminalRequest
		}
		return request.Session, nil // host grant and generation are independently checked in the daemon mux.
	}
	if target := request.Manual; target != nil {
		if session.ID != request.Session || session.ProjectID != os.Getenv("AO_QA_CLAUDE_PROJECT") || session.Kind != "worker" || session.Harness != "claude-code" || session.Mode != "tui" || session.IsTerminated || session.ReviewOnly || session.Generation != target.Generation || !strings.HasPrefix(session.Generation, domain.ManualClaudeLaunchPrefix) {
			return "", errTerminalRequest
		}
		return request.Session, nil // The daemon still fences exact generation and liveness.
	}
	switch {
	case session.ID != request.Session:
		return "", errTerminalSession
	case session.IsTerminated:
		return "", errTerminalTerminated
	case session.Activity.State == "exited":
		return "", errTerminalExited
	case session.TerminalHandleID == "" || strings.HasPrefix(session.Generation, domain.ManualClaudeLaunchPrefix):
		// Login screens must not leak to accounts granted only ordinary viewing.
		return "", errTerminalMissing
	}
	if _, err := probe(); err != nil {
		return "", err
	}
	return session.TerminalHandleID, nil
}

// relayTerminal streams one session's terminal as newline-delimited mux
// frames. Only explicitly granted, daemon-bound terminals receive input.
func relayTerminal(ctx context.Context, in io.Reader, out *bufio.Writer, request remoteTerminalRequest, read localRead, dial func(context.Context) (muxConn, error)) error {
	if request.ShellInput != nil {
		if request.Session != "" || request.Shell != "" || request.Manual != nil || request.Interactive != nil {
			return errTerminalRequest
		}
		request.Session = request.ShellInput.Shell
	}
	if request.Shell != "" {
		if request.Session != "" || request.Manual != nil || request.Interactive != nil || request.Shell != sshShellAlias(request.ExpectHost) {
			return errTerminalRequest
		}
		request.Session = request.Shell
	}
	if request.Interactive != nil {
		if request.Session != "" || request.Manual != nil || request.Shell != "" {
			return errTerminalRequest
		}
		request.Session = request.Interactive.Session
	}
	if request.Manual != nil {
		if request.Session != "" {
			return errTerminalRequest
		}
		request.Session = request.Manual.Worker
	}
	handle, err := terminalHandle(ctx, request, read)
	if err == nil {
		var conn muxConn
		if conn, err = dial(ctx); err == nil {
			defer func() { _ = conn.Close() }()
			ctx, cancel := context.WithCancel(ctx)
			defer cancel()
			// Do not consume caller input until the daemon has accepted the
			// generation. An early EOF must not mask a launch refusal.
			bound := request.Manual != nil || request.Interactive != nil || request.ShellInput != nil
			if bound {
				first, readErr := conn.Read(ctx)
				if readErr != nil {
					return errTerminalUnavailable
				}
				if first.Ch == "terminal" && first.Type == "error" && first.ID == request.Session {
					_ = writeTerminalFrame(out, first)
					return errTerminalUnavailable
				}
				if first.Ch != "system" || first.Type != "ready" ||
					(request.Manual != nil && (!strings.HasPrefix(first.Generation, domain.ManualClaudeLaunchPrefix) || (!request.Manual.Start && first.Generation != request.Manual.Generation))) ||
					(request.Interactive != nil && first.Generation != request.Interactive.Generation) ||
					(request.ShellInput != nil && first.Generation != request.ShellInput.Generation) {
					return errTerminalFrame
				}
				if err := writeTerminalFrame(out, first); err != nil {
					return err
				}
			}
			go func() {
				defer cancel()
				_ = sendTerminalFramesWithPolicy(ctx, in, conn, request.Session, handle, bound, request.ShellInput != nil)
			}()
			return writeTerminalFrames(ctx, out, conn, request.Session, handle, bound)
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
	for _, known := range []error{errTerminalRequest, errTerminalHost, errTerminalSession, errTerminalTerminated, errTerminalExited, errTerminalMissing} {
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

func writeTerminalFrames(ctx context.Context, out *bufio.Writer, conn muxConn, session, handle string, manual bool) error {
	if !manual {
		if err := writeTerminalFrame(out, muxFrame{Ch: "system", Type: "ready"}); err != nil {
			return err
		}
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
		if manual && frame.Type == "error" {
			return errTerminalUnavailable
		}
		if frame.Type == "exited" || frame.Type == "error" {
			return nil
		}
	}
	return nil
}

func sendTerminalFrames(ctx context.Context, in io.Reader, conn muxConn, session, handle string, manual bool) error {
	return sendTerminalFramesWithPolicy(ctx, in, conn, session, handle, manual, false)
}

func sendTerminalFramesWithPolicy(ctx context.Context, in io.Reader, conn muxConn, session, handle string, manual, shellInput bool) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 4096), terminalLineLimit)
	opened := false
	for scanner.Scan() {
		frame, ok := relayClientFrame(scanner.Bytes(), session, handle, &opened, manual)
		if !ok {
			return errTerminalFrame
		}
		if frame == nil {
			continue
		}
		if shellInput && frame.Ch == "terminal" {
			if frame.Type == "resize" {
				continue
			}
			if frame.Type == "data" {
				raw, err := base64.StdEncoding.DecodeString(frame.Data)
				if err != nil || len(raw) == 0 {
					continue
				}
			}
			frame.Cols, frame.Rows, frame.Force = 0, 0, false
		}
		if err := conn.Write(ctx, *frame); err != nil {
			return err
		}
	}
	return scanner.Err()
}

// relayClientFrame rebuilds one caller frame for the daemon. nil keeps the
// stream open without sending anything; false means the frame was malformed.
func relayClientFrame(line []byte, session, handle string, opened *bool, manual bool) (*muxFrame, bool) {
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
	case "data":
		if !manual || !*opened || frame.Data == "" {
			return nil, true
		}
		return &muxFrame{Ch: "terminal", Type: "data", ID: handle, Data: frame.Data}, true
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
	frame.ID, frame.Data, frame.Role, frame.Error, frame.Generation = handle, "", "", "", ""
	frame.Cols, frame.Rows = clampGrid(frame.Cols), clampGrid(frame.Rows)
	return &frame, true
}

func clampGrid(n uint16) uint16 {
	if n > terminalMaxGrid {
		return terminalMaxGrid
	}
	return n
}
