package stateaudit

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty"
)

// fakeHost is a loopback pty-host that answers the two read-only requests and
// records every frame it is sent.
type fakeHost struct {
	addr     string
	alive    bool
	protocol int
	screen   string
	// silent leaves the screen request unanswered, like a hung host.
	silent bool

	mu      sync.Mutex
	frames  []byte   // request types, in arrival order
	payload []string // the JSON body of each screen request
}

func startFakeHost(t *testing.T, alive bool, protocol int, screen string) *fakeHost {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &fakeHost{addr: listener.Addr().String(), alive: alive, protocol: protocol, screen: screen}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go h.serve(conn)
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return h
}

func (h *fakeHost) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	parser := conpty.NewMessageParser(func(kind byte, payload []byte) {
		h.mu.Lock()
		h.frames = append(h.frames, kind)
		h.mu.Unlock()
		switch kind {
		case conpty.MsgStatusReq:
			status := fmt.Sprintf(`{"alive":%t,"pid":1,"protocolVersion":%d}`, h.alive, h.protocol)
			frame, _ := conpty.EncodeMessage(conpty.MsgStatusRes, []byte(status))
			_, _ = conn.Write(frame)
		case conpty.MsgGetStyledOutputReq:
			h.mu.Lock()
			h.payload = append(h.payload, string(payload))
			h.mu.Unlock()
			if h.silent {
				return
			}
			frame, _ := conpty.EncodeMessage(conpty.MsgGetStyledOutputRes, []byte(h.screen))
			_, _ = conn.Write(frame)
		}
	})
	buf := make([]byte, 4096)
	for {
		n, err := conn.Read(buf)
		if n > 0 {
			parser.Feed(buf[:n])
		}
		if err != nil {
			return
		}
	}
}

func (h *fakeHost) requests() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.frames)
}

func (h *fakeHost) screenRequests() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.payload)
}

func newCollector(t *testing.T) (*Collector, string) {
	t.Helper()
	runFile := filepath.Join(t.TempDir(), "running.json")
	c := &Collector{
		RunFilePath: runFile,
		PidAlive:    func(pid int) bool { return pid == os.Getpid() },
		Tmux: func(context.Context, ...string) ([]byte, error) {
			t.Fatalf("tmux must not be run for this case")
			return nil, nil
		},
		Now: func() time.Time { return auditNow },
	}
	return c, filepath.Join(filepath.Dir(runFile), "windows-pty-hosts.json")
}

func TestTerminalsReadTheRegistryWithoutPruning(t *testing.T) {
	c, registry := newCollector(t)
	host := startFakeHost(t, true, 3, idleViewport(""))
	raw := fmt.Sprintf(`[{"sessionId":"s-live","ptyHostPid":%d,"pipePath":%q,"registeredAt":"2026-12-22T00:00:00Z"},`+
		`{"sessionId":"s-dead","ptyHostPid":2147483646,"pipePath":"127.0.0.1:1","registeredAt":"2026-12-22T00:00:00Z"}]`,
		os.Getpid(), host.addr)
	if err := os.WriteFile(registry, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	terminals, err := c.Terminals(context.Background(), []Session{worker("s-live", "idle")})
	if err != nil {
		t.Fatalf("Terminals: %v", err)
	}
	want := []Terminal{
		{SessionID: "s-live", Kind: KindPTY, Ref: "pty-host pid " + fmt.Sprint(os.Getpid()), Addr: host.addr, Live: true},
		{SessionID: "s-dead", Kind: KindPTY, Ref: "pty-host pid 2147483646", Addr: "127.0.0.1:1", Live: false},
	}
	if !slices.Equal(terminals, want) {
		t.Fatalf("terminals = %+v, want %+v", terminals, want)
	}
	// Scan would have rewritten the file without the dead entry. The audit
	// leaves it exactly as the daemon wrote it.
	if after, err := os.ReadFile(registry); err != nil || string(after) != raw {
		t.Fatalf("registry changed under the audit: %q %v", after, err)
	}
	if len(host.requests()) != 0 {
		t.Fatalf("enumerating terminals must not talk to a host, got requests %v", host.requests())
	}
}

func TestTerminalsReportAnUnreadableRegistry(t *testing.T) {
	c, registry := newCollector(t)
	if err := os.WriteFile(registry, []byte(`[{"sessionId":`), 0o600); err != nil {
		t.Fatal(err)
	}
	terminals, err := c.Terminals(context.Background(), nil)
	if !errors.Is(err, ErrRegistryUnreadable) || len(terminals) != 0 {
		t.Fatalf("Terminals = %+v, %v, want no terminals and ErrRegistryUnreadable", terminals, err)
	}
}

// tmuxScript answers each tmux command from a queue and records every call.
type tmuxScript struct {
	replies []string // "output" or "output|error"
	calls   [][]string
}

func (s *tmuxScript) run(ctx context.Context, args ...string) ([]byte, error) {
	s.calls = append(s.calls, args)
	if len(s.replies) == 0 {
		return nil, errors.New("unexpected tmux call: " + strings.Join(args, " "))
	}
	reply := s.replies[0]
	s.replies = s.replies[1:]
	output, failure, _ := strings.Cut(reply, "|")
	if failure != "" {
		return []byte(output), errors.New(failure)
	}
	return []byte(output), nil
}

// A tmux-routed session is looked up the way the tmux runtime looks for it:
// on the daemon's socket and, once that server definitively lacks it and the
// daemon has a private socket, once on the machine's default socket, where
// sessions older than the private socket live. Every command names its server.
func TestTerminalsLookWhereTheRuntimeLooks(t *testing.T) {
	legacy := withHandle(worker("demo-9", "idle"), "demo-9")
	onAO := []string{"-L", "ao", "has-session", "-t", "=demo-9"}
	onDefault := []string{"-L", "default", "has-session", "-t", "=demo-9"}
	absent := "can't find session: demo-9|exit status 1"
	privateGone := "no server running on /tmp/tmux-501/ao|exit status 1"
	mismatch := "protocol version mismatch (client 8, server 6)|exit status 1"
	tests := []struct {
		name     string
		socket   string // the daemon's tmux socket; "" is the machine default
		replies  []string
		wantArgs [][]string // the tmux commands that are made, in order
		wantRef  string
		// wantSocket is where the found session lives; "" is the default socket.
		wantSocket string
		wantErr    error
	}{
		{
			name: "on the daemon's private socket", socket: "ao", replies: []string{""},
			wantArgs: [][]string{onAO}, wantRef: "tmux ao session demo-9", wantSocket: "ao",
		},
		{
			name: "on the default socket when that is the daemon's own", socket: "", replies: []string{""},
			wantArgs: [][]string{onDefault}, wantRef: "tmux default session demo-9",
		},
		{
			name: "older than the private socket, so on the default one", socket: "ao",
			replies:  []string{absent, ""},
			wantArgs: [][]string{onAO, onDefault}, wantRef: "tmux default session demo-9",
		},
		{
			name: "private server gone, session left on the default one", socket: "ao",
			replies:  []string{privateGone, ""},
			wantArgs: [][]string{onAO, onDefault}, wantRef: "tmux default session demo-9",
		},
		{
			name: "on neither server", socket: "ao",
			replies:  []string{absent, "no server running on /tmp/tmux-501/default|exit status 1"},
			wantArgs: [][]string{onAO, onDefault},
		},
		{
			name: "the default socket is the daemon's own and the session is gone", socket: "", replies: []string{absent},
			wantArgs: [][]string{onDefault},
		},
		{
			name: "a server that cannot be asked is not an absent session", socket: "ao",
			replies:  []string{mismatch},
			wantArgs: [][]string{onAO}, wantErr: ErrTmuxUnavailable,
		},
		{
			name: "absent from the private socket, the default one cannot be asked", socket: "ao",
			replies:  []string{absent, mismatch},
			wantArgs: [][]string{onAO, onDefault}, wantErr: ErrTmuxUnavailable,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := newCollector(t)
			script := &tmuxScript{replies: tt.replies}
			c.TmuxSocket, c.TmuxSocketKnown, c.Tmux = tt.socket, true, script.run

			terminals, err := c.Terminals(context.Background(), []Session{worker("direct-1", "idle"), legacy})
			// A direct session never reaches tmux, nothing is enumerated, and
			// each server is asked at most once, about the exact session name.
			sameCalls := slices.EqualFunc(script.calls, tt.wantArgs, func(a, b []string) bool { return slices.Equal(a, b) })
			if !sameCalls {
				t.Fatalf("tmux calls = %q, want %q", script.calls, tt.wantArgs)
			}
			var found []Terminal
			for _, terminal := range terminals {
				if terminal.Kind == KindTMux {
					found = append(found, terminal)
				}
			}
			switch {
			case tt.wantErr != nil:
				if !errors.Is(err, tt.wantErr) || len(found) != 0 {
					t.Fatalf("tmux terminals = %+v, %v, want none and %v", found, err, tt.wantErr)
				}
			case tt.wantRef != "":
				if err != nil || len(found) != 1 || found[0].SessionID != "demo-9" || found[0].Ref != tt.wantRef || found[0].Socket != tt.wantSocket || !found[0].Live {
					t.Fatalf("tmux terminal = %+v, %v, want %q", found, err, tt.wantRef)
				}
			default:
				if err != nil || len(found) != 0 {
					t.Fatalf("an absent tmux session is no terminal and no error: %+v, %v", found, err)
				}
			}
		})
	}
}

// Without the daemon's socket name a lookup could land on the person's own
// tmux server, so the collector runs no tmux command at all and says why.
func TestTerminalsDoNotAskTmuxWhenTheSocketIsUnknown(t *testing.T) {
	c, _ := newCollector(t)
	legacy := withHandle(worker("demo-9", "idle"), "demo-9")

	terminals, err := c.Terminals(context.Background(), []Session{worker("direct-1", "idle"), legacy})
	if !errors.Is(err, ErrTmuxSocketUnknown) || len(terminals) != 0 {
		t.Fatalf("Terminals = %+v, %v, want no terminals and ErrTmuxSocketUnknown", terminals, err)
	}
}

func TestReadPtyHost(t *testing.T) {
	t.Run("renders the screen through status-style requests only", func(t *testing.T) {
		host := startFakeHost(t, true, 3, idleViewport(""))
		c, _ := newCollector(t)
		screen, err := c.Read(context.Background(), Terminal{Kind: KindPTY, Addr: host.addr})
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		if screen.Text != idleViewport("") || !screen.ChildAlive || screen.Source != sourcePTY || !screen.ReadAt.Equal(auditNow) {
			t.Fatalf("screen = %+v", screen)
		}
		if want := []byte{conpty.MsgStatusReq, conpty.MsgGetStyledOutputReq}; !slices.Equal(host.requests(), want) {
			t.Fatalf("requests = %v, want only %v: no input, resize or kill", host.requests(), want)
		}
		if want := []string{`{"lines":40}`}; !slices.Equal(host.screenRequests(), want) {
			t.Fatalf("screen requests = %q, want %q", host.screenRequests(), want)
		}
	})
	t.Run("reports the hosted command exited", func(t *testing.T) {
		host := startFakeHost(t, false, 3, "")
		c, _ := newCollector(t)
		screen, err := c.Read(context.Background(), Terminal{Kind: KindPTY, Addr: host.addr})
		if err != nil || screen.ChildAlive {
			t.Fatalf("screen = %+v, %v, want ChildAlive false", screen, err)
		}
	})
	tests := []struct {
		name    string
		host    func(t *testing.T) *fakeHost
		wantWhy string
	}{
		{name: "nothing listens at the address", wantWhy: "host_unreachable", host: func(t *testing.T) *fakeHost {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := listener.Addr().String()
			if err := listener.Close(); err != nil {
				t.Fatal(err)
			}
			return &fakeHost{addr: addr}
		}},
		{name: "host too old to render a screen", wantWhy: "styled_output_unsupported", host: func(t *testing.T) *fakeHost {
			return startFakeHost(t, true, 1, "")
		}},
		{name: "host never answers the screen request", wantWhy: "screen_read_timeout", host: func(t *testing.T) *fakeHost {
			return startFakeHost(t, true, 3, "")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := tt.host(t)
			if tt.wantWhy == "screen_read_timeout" {
				host.silent = true
			}
			c, _ := newCollector(t)
			_, err := c.Read(context.Background(), Terminal{Kind: KindPTY, Addr: host.addr})
			var readErr *ReadError
			if !errors.As(err, &readErr) || readErr.Reason != tt.wantWhy {
				t.Fatalf("Read error = %v, want %s", err, tt.wantWhy)
			}
			if tt.wantWhy == "styled_output_unsupported" && len(host.requests()) != 1 {
				t.Fatalf("a host that cannot render must not be asked for a screen: %v", host.requests())
			}
		})
	}
	t.Run("unknown kind", func(t *testing.T) {
		c, _ := newCollector(t)
		_, err := c.Read(context.Background(), Terminal{Kind: "serial"})
		var readErr *ReadError
		if !errors.As(err, &readErr) || readErr.Reason != "screen_read_failed" {
			t.Fatalf("Read error = %v", err)
		}
	})
}

func TestReadTmuxPane(t *testing.T) {
	t.Run("captures the pane on its socket", func(t *testing.T) {
		script := &tmuxScript{replies: []string{idleViewport("")}}
		c, _ := newCollector(t)
		c.Tmux = script.run
		screen, err := c.Read(context.Background(), Terminal{Kind: KindTMux, Socket: "ao", Name: "demo-9"})
		if err != nil || screen.Text != idleViewport("") || !screen.ChildAlive || screen.Source != sourceTMux {
			t.Fatalf("screen = %+v, %v", screen, err)
		}
		if want := []string{"-L", "ao", "capture-pane", "-e", "-t", "demo-9", "-p", "-S", "-40"}; !slices.Equal(script.calls[0], want) {
			t.Fatalf("tmux args = %q, want %q: print to stdout, no buffer, no input", script.calls[0], want)
		}
	})
	t.Run("names the default socket for a session older than the private one", func(t *testing.T) {
		script := &tmuxScript{replies: []string{idleViewport("")}}
		c, _ := newCollector(t)
		c.Tmux = script.run
		if _, err := c.Read(context.Background(), Terminal{Kind: KindTMux, Name: "demo-9"}); err != nil {
			t.Fatalf("Read: %v", err)
		}
		if want := []string{"-L", "default", "capture-pane", "-e", "-t", "demo-9", "-p", "-S", "-40"}; !slices.Equal(script.calls[0], want) {
			t.Fatalf("tmux args = %q, want %q: the server is named, never inherited", script.calls[0], want)
		}
	})
	t.Run("reports a failed capture", func(t *testing.T) {
		script := &tmuxScript{replies: []string{"can't find session: demo-9|exit status 1"}}
		c, _ := newCollector(t)
		c.Tmux = script.run
		_, err := c.Read(context.Background(), Terminal{Kind: KindTMux, Name: "demo-9"})
		var readErr *ReadError
		if !errors.As(err, &readErr) || readErr.Reason != "tmux_unreadable" {
			t.Fatalf("Read error = %v", err)
		}
	})
}
