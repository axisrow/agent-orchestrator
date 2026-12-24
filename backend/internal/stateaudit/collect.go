package stateaudit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/runtimeselect"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

const (
	// defaultLines is how much of a viewport is read, the same tail the
	// activity observer looks at.
	defaultLines = 40

	sourcePTY  = "pty-host"
	sourceTMux = "tmux"
)

// Collector reads live AO state for the audit and changes none of it. It is
// meant for a process of its own beside a daemon that keeps running: it reads
// the pty-host registry without pruning it, asks each host only for its status
// and its rendered screen, and asks tmux for a session only where the tmux
// runtime itself would look for it.
type Collector struct {
	// RunFilePath is the daemon's running.json. The pty-host registry lives
	// beside it, one per AO instance.
	RunFilePath string
	// TmuxSocket is the tmux socket the daemon runs its tmux-backed sessions
	// on, as the daemon names it; empty is the machine's default socket.
	TmuxSocket string
	// TmuxSocketKnown is false when neither the daemon nor the environment
	// says which tmux server that is. tmux is then not asked at all: without
	// the daemon's socket there is no telling a runtime's session from a
	// person's own on the default one.
	TmuxSocketKnown bool
	// PidAlive reports whether a pty-host process still exists.
	PidAlive func(int) bool
	// Tmux runs one tmux command and returns its combined output.
	Tmux func(ctx context.Context, args ...string) ([]byte, error)
	// Lines is how many rows of a viewport are read; zero selects 40.
	Lines int
	// Now is the clock; nil selects time.Now.
	Now func() time.Time
}

// Terminals enumerates the terminals AO hosts: every pty-host the registry
// lists, live or not, and the tmux session of each session whose handle routes
// to tmux. A tmux session is looked up by exact name, on the servers the tmux
// runtime looks on for that session and on no other, so a person's own tmux
// sessions are never listed or read.
func (c *Collector) Terminals(ctx context.Context, sessions []Session) ([]Terminal, error) {
	ptyregistry.SetRunFilePath(c.RunFilePath)
	entries, complete, err := ptyregistry.Read(ctx)
	terminals := make([]Terminal, 0, len(entries))
	for _, entry := range entries {
		terminals = append(terminals, Terminal{
			SessionID: entry.SessionID,
			Kind:      KindPTY,
			Ref:       "pty-host pid " + strconv.Itoa(entry.PtyHostPID),
			Addr:      entry.PipePath,
			Live:      entry.PtyHostPID > 0 && c.alive(entry.PtyHostPID),
		})
	}
	var inventoryErr error
	if !complete {
		inventoryErr = fmt.Errorf("%w: %w", ErrRegistryUnreadable, err)
	}
	for _, s := range sessions {
		if s.Handle == "" || directHandle(s.Handle) {
			continue
		}
		if !c.TmuxSocketKnown {
			// One answer for every tmux-routed session, and no command run.
			inventoryErr = errors.Join(inventoryErr, ErrTmuxSocketUnknown)
			break
		}
		terminal, found, probeErr := c.tmuxTerminal(ctx, s.Handle)
		if found {
			terminal.SessionID = s.ID
			terminals = append(terminals, terminal)
		}
		if probeErr != nil {
			inventoryErr = errors.Join(inventoryErr, fmt.Errorf("%w: %w", ErrTmuxUnavailable, probeErr))
		}
	}
	return terminals, inventoryErr
}

func directHandle(handle string) bool { return runtimeselect.IsDirectHandle(handle) }

// alive reports whether a registered pty-host process is really running.
func (c *Collector) alive(pid int) bool { return c.PidAlive != nil && c.PidAlive(pid) }

// tmuxTerminal finds the tmux session a handle names the way the runtime does
// (socketForSession in the tmux adapter): on the daemon's socket and, only
// once that server definitively lacks it and the daemon has a private socket,
// once more on the machine's default socket. Sessions that predate the
// private socket live there, and the runtime operates them as its own.
// An inconclusive answer never counts as absence, so it never redirects.
func (c *Collector) tmuxTerminal(ctx context.Context, name string) (Terminal, bool, error) {
	terminal, found, err := c.tmuxTerminalOn(ctx, c.TmuxSocket, name)
	if found || err != nil || c.TmuxSocket == "" {
		return terminal, found, err
	}
	return c.tmuxTerminalOn(ctx, "", name)
}

// tmuxTerminalOn asks one tmux server for the session by exact name.
func (c *Collector) tmuxTerminalOn(ctx context.Context, socket, name string) (Terminal, bool, error) {
	out, err := c.Tmux(ctx, tmuxArgs(socket, "has-session", "-t", "="+name)...)
	if err == nil {
		return Terminal{Kind: KindTMux, Ref: "tmux " + socketName(socket) + " session " + name, Socket: socket, Name: name, Live: true}, true, nil
	}
	if !tmuxAbsent(string(out)) {
		return Terminal{}, false, fmt.Errorf("has-session %q on socket %q: %w: %s", name, socketName(socket), err, strings.TrimSpace(string(out)))
	}
	return Terminal{}, false, nil
}

// tmuxArgs places a command on a tmux socket. The machine's default socket is
// named too: a bare tmux honors an inherited TMUX, so an auditor working
// inside a tmux pane would otherwise be answered by that nested server.
func tmuxArgs(socket string, args ...string) []string {
	return append([]string{"-L", socketName(socket)}, args...)
}

func socketName(socket string) string {
	if socket == "" {
		return "default"
	}
	return socket
}

// tmuxAbsent reports tmux's own word for "there is no such session here",
// which covers a server that is not running. Any other failure is
// inconclusive and must not read as absence.
func tmuxAbsent(out string) bool {
	out = strings.ToLower(out)
	return strings.Contains(out, "can't find session") ||
		strings.Contains(out, "no such session") ||
		strings.Contains(out, "session not found") ||
		strings.Contains(out, "no server running") ||
		(strings.Contains(out, "error connecting") && strings.Contains(out, "no such file or directory"))
}

// Read renders a terminal's current viewport. It never attaches a viewer and
// never writes to the terminal.
func (c *Collector) Read(ctx context.Context, terminal Terminal) (Screen, error) {
	switch terminal.Kind {
	case KindTMux:
		out, err := c.Tmux(ctx, tmuxArgs(terminal.Socket, "capture-pane", "-e", "-t", terminal.Name, "-p", "-S", fmt.Sprintf("-%d", c.lines()))...)
		if err != nil {
			return Screen{}, &ReadError{Reason: "tmux_unreadable", Err: fmt.Errorf("capture-pane %q: %w: %s", terminal.Name, err, strings.TrimSpace(string(out)))}
		}
		return Screen{Text: string(out), ChildAlive: true, Source: sourceTMux, ReadAt: c.now()}, nil
	case KindPTY:
		view := conpty.Observe(ctx, terminal.Addr, c.lines())
		switch {
		case !view.Reachable && view.Refused:
			return Screen{}, &ReadError{Reason: "host_unreachable"}
		case !view.Reachable:
			return Screen{}, &ReadError{Reason: "host_probe_failed", Err: view.Err}
		case errors.Is(view.Err, ports.ErrStyledTerminalOutputUnavailable):
			return Screen{}, &ReadError{Reason: "styled_output_unsupported", Err: view.Err}
		case !view.ScreenRead && view.ScreenTimeout:
			return Screen{}, &ReadError{Reason: "screen_read_timeout", Err: view.Err}
		case !view.ScreenRead:
			return Screen{}, &ReadError{Reason: "screen_read_failed", Err: view.Err}
		}
		return Screen{Text: view.Screen, ChildAlive: view.ChildAlive, Source: sourcePTY, ReadAt: c.now()}, nil
	default:
		return Screen{}, &ReadError{Reason: "screen_read_failed", Err: fmt.Errorf("unknown terminal kind %q", terminal.Kind)}
	}
}

func (c *Collector) lines() int {
	if c.Lines <= 0 {
		return defaultLines
	}
	return c.Lines
}

func (c *Collector) now() time.Time {
	if c.Now == nil {
		return time.Now()
	}
	return c.Now()
}
