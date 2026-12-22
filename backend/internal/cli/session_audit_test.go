package cli

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
	"github.com/aoagents/agent-orchestrator/backend/internal/stateaudit"
)

// auditSentinel stands in for whatever a terminal shows: a project name, a
// path, a draft. None of it may reach the report.
const auditSentinel = "PRIVATE-SCREEN-SENTINEL-71c9"

// auditIdleScreen is the bottom of an idle Claude Code viewport.
func auditIdleScreen() string {
	rule := strings.Repeat("─", 70)
	return "⏺ Finished working on " + auditSentinel + "\n\n✻ Worked for 2m\n" + rule + "\n❯ \n" + rule +
		"\n  model " + auditSentinel + "\n  auto mode on\n"
}

// auditHost is a loopback pty-host answering the audit's two read-only
// requests, as the daemon's own observer sends them.
type auditHost struct {
	addr     string
	screen   string
	mu       sync.Mutex
	requests []byte
}

func startAuditHost(t *testing.T, screen string) *auditHost {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h := &auditHost{addr: listener.Addr().String(), screen: screen}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				parser := conpty.NewMessageParser(func(kind byte, _ []byte) {
					h.mu.Lock()
					h.requests = append(h.requests, kind)
					h.mu.Unlock()
					switch kind {
					case conpty.MsgStatusReq:
						frame, _ := conpty.EncodeMessage(conpty.MsgStatusRes, []byte(`{"alive":true,"pid":1,"protocolVersion":3}`))
						_, _ = conn.Write(frame)
					case conpty.MsgGetStyledOutputReq:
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
			}()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	return h
}

func (h *auditHost) got() []byte {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]byte(nil), h.requests...)
}

func auditSessionJSON(id, project, kind, activity, handle string) string {
	b, _ := json.Marshal(map[string]any{
		"id": id, "projectId": project, "kind": kind, "mode": "tui", "harness": "claude-code",
		"status": activity, "activity": map[string]any{"state": activity, "lastActivityAt": "2026-06-02T12:00:00Z"},
		"isTerminated": false, "terminalHandleId": handle, "provisionState": "ready",
		"displayName": auditSentinel,
	})
	return string(b)
}

// auditWorld is a daemon with four sessions and one registered pty-host:
// a worker on that host, a standalone session with no terminal, a worker on
// a tmux pane, and an exited worker.
type auditWorld struct {
	host *auditHost
	// mu guards what the audit touched: the daemon stub answers on its own
	// goroutines.
	mu        sync.Mutex
	port      int      // the daemon stub's loopback port
	requests  []string // daemon requests, in order
	tmuxCalls [][]string
}

// nameTmuxSocket republishes the daemon's handshake with its tmux socket
// named, the way a current daemon does; "" is the machine's default socket.
func (w *auditWorld) nameTmuxSocket(t *testing.T, cfg testConfig, socket string) {
	t.Helper()
	if err := runfile.Write(cfg.runFile, runfile.Info{
		PID: os.Getpid(), Port: w.port, StartedAt: time.Unix(100, 0).UTC(), TmuxSocketName: &socket,
	}); err != nil {
		t.Fatalf("write run-file: %v", err)
	}
}

func (w *auditWorld) recordRequest(request string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.requests = append(w.requests, request)
}

func (w *auditWorld) recordTmux(args []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.tmuxCalls = append(w.tmuxCalls, slices.Clone(args))
}

func (w *auditWorld) recorded() ([]string, [][]string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.requests), slices.Clone(w.tmuxCalls)
}

func newAuditWorld(t *testing.T) (*auditWorld, testConfig, Deps) {
	t.Helper()
	world := &auditWorld{host: startAuditHost(t, auditIdleScreen())}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		world.recordRequest(r.Method + " " + r.URL.RequestURI())
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/sessions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"sessions":[`+strings.Join([]string{
			auditSessionJSON("t-1", "demo", "worker", "idle", "t-1"),
			auditSessionJSON("w-1", "demo", "worker", "idle", "ptyhost-v1:w-1"),
			auditSessionJSON("x-1", "demo", "worker", "exited", "ptyhost-v1:x-1"),
			auditSessionJSON("standalone-1", "", "worker", "idle", ""),
		}, ",")+`]}`)
	}))
	t.Cleanup(srv.Close)
	world.port = serverPort(t, srv.URL)
	cfg := setConfigEnv(t)
	// A daemon older than the tmux socket field: its handshake leaves the
	// name out, so the environment is all the audit has.
	writeRunFileFor(t, cfg, srv)
	t.Setenv("AO_TMUX_SOCKET_NAME", "ao")
	t.Setenv("AO_TMUX_BINARY", "")

	registry := filepath.Join(filepath.Dir(cfg.runFile), "windows-pty-hosts.json")
	entry, _ := json.Marshal([]map[string]any{{
		"sessionId": "w-1", "ptyHostPid": os.Getpid(), "pipePath": world.host.addr, "registeredAt": "2026-06-02T12:00:00Z",
	}})
	if err := os.WriteFile(registry, entry, 0o600); err != nil {
		t.Fatal(err)
	}
	deps := Deps{
		ProcessAlive: func(int) bool { return true },
		Executable:   func() (string, error) { return "/tmp/ao-under-test", nil },
		LookPath:     func(string) (string, error) { return "/usr/bin/tmux", nil },
		CommandOutput: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			world.recordTmux(args)
			if args[2] == "has-session" {
				return nil, nil
			}
			return []byte(auditIdleScreen()), nil
		},
	}
	return world, cfg, deps
}

func TestSessionAudit_JSONReport(t *testing.T) {
	world, _, deps := newAuditWorld(t)

	out, errOut, err := executeCLI(t, deps, "session", "audit", "--json")
	if err != nil {
		t.Fatalf("session audit failed: %v\nstderr=%s", err, errOut)
	}
	var report stateaudit.Report
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}

	results := make(map[string]string)
	for _, row := range report.Rows {
		results[row.SessionID] = string(row.Result) + "|" + row.Observed.Code + "|" + strings.Join(row.Reasons, ",")
	}
	want := map[string]string{
		"w-1":          "match|idle_composer|",
		"t-1":          "match|idle_composer|",
		"standalone-1": "unverified||no_runtime_handle",
		"x-1":          "out_of_scope||exited_not_compared",
	}
	if len(results) != len(want) {
		t.Fatalf("rows = %v, want %v", results, want)
	}
	for id, wantRow := range want {
		if results[id] != wantRow {
			t.Fatalf("row %s = %q, want %q (all %v)", id, results[id], wantRow, results)
		}
	}
	s := report.Summary
	if want := (stateaudit.TerminalCounts{Found: 2, Live: 2, Joined: 2}); s.Terminals != want {
		t.Fatalf("terminals = %+v, want %+v", s.Terminals, want)
	}
	if s.InScope != 3 || s.WithLiveTerminal != 2 || s.Sessions[stateaudit.ClassExited] != 1 || s.Sessions[stateaudit.ClassWorker] != 2 || s.Sessions[stateaudit.ClassStandalone] != 1 {
		t.Fatalf("summary = %+v", s)
	}
	for result, want := range map[stateaudit.Result]int{
		stateaudit.ResultMatch: 2, stateaudit.ResultUnverified: 1, stateaudit.ResultOutOfScope: 1,
		stateaudit.ResultMissedState: 0, stateaudit.ResultFalseStatus: 0,
	} {
		if s.Results[result] != want {
			t.Fatalf("results[%s] = %d, want %d (all %v)", result, s.Results[result], want, s.Results)
		}
	}
	for _, row := range report.Rows {
		if row.Result != stateaudit.ResultMatch {
			continue
		}
		source := map[string]string{"w-1": "pty-host", "t-1": "tmux"}[row.SessionID]
		if row.Observed.Source != source || row.Observed.ReadAt.IsZero() || row.Terminal == nil {
			t.Fatalf("a compared row names its terminal, evidence source and time: %+v", row)
		}
	}
	if strings.Contains(out+errOut, auditSentinel) {
		t.Fatalf("the report leaked terminal text:\n%s%s", out, errOut)
	}
	assertAuditReadOnly(t, world, "ao")
}

func TestSessionAudit_Summary(t *testing.T) {
	world, _, deps := newAuditWorld(t)

	out, errOut, err := executeCLI(t, deps, "session", "audit")
	if err != nil {
		t.Fatalf("session audit failed: %v\nstderr=%s", err, errOut)
	}
	for _, want := range []string{
		"sessions: 4 listed (2 worker, 1 standalone, 0 orchestrator, 1 exited)",
		"terminals: 2 found (2 live, 2 joined to a listed session, 0 unmatched, 0 reviewer panes)",
		"in scope: 3, with a live terminal: 2",
		"results: 2 match, 0 missed state, 0 false status, 1 unverified, 1 out of scope",
		"unverified: no_runtime_handle=1",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("summary missing %q:\n%s", want, out)
		}
	}
	// The table lists the one row that needs a person: what AO says, what was
	// seen, and why it stopped there.
	var table []string
	for _, line := range strings.Split(out, "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && slices.Contains([]string{"w-1", "t-1", "x-1"}, fields[0]) {
			t.Fatalf("an agreeing or out-of-scope row has no line in the summary:\n%s", out)
		}
		if strings.HasPrefix(line, "standalone-1") {
			table = strings.Fields(line)
		}
	}
	if want := []string{"standalone-1", "standalone", "idle", "-", "unverified", "no_runtime_handle"}; !slices.Equal(table, want) {
		t.Fatalf("table row = %q, want %q:\n%s", table, want, out)
	}
	if strings.Contains(out+errOut, auditSentinel) {
		t.Fatalf("the summary leaked terminal text:\n%s%s", out, errOut)
	}
	assertAuditReadOnly(t, world, "ao")
}

// The daemon is the only process that holds its tmux socket name. An auditor
// started from a shell without it takes the name from the daemon's handshake,
// and the daemon's word wins over whatever the shell says.
func TestSessionAudit_TakesTheTmuxSocketFromTheDaemon(t *testing.T) {
	for name, socket := range map[string]string{"private": "ao", "default": ""} {
		t.Run(name, func(t *testing.T) {
			world, cfg, deps := newAuditWorld(t)
			world.nameTmuxSocket(t, cfg, socket)
			t.Setenv("AO_TMUX_SOCKET_NAME", "not-the-daemons")

			if _, _, err := executeCLI(t, deps, "session", "audit", "--json"); err != nil {
				t.Fatal(err)
			}
			assertAuditReadOnly(t, world, socket)
		})
	}
}

// A daemon older than the socket field leaves it out of its handshake. Without
// the name the audit must not guess a tmux server: a person's own session
// there could be read as evidence. It runs no tmux command and says why.
func TestSessionAudit_DoesNotGuessATmuxSocket(t *testing.T) {
	world, _, deps := newAuditWorld(t)
	t.Setenv("AO_TMUX_SOCKET_NAME", "")

	out, errOut, err := executeCLI(t, deps, "session", "audit", "--json")
	if err != nil {
		t.Fatalf("session audit failed: %v\nstderr=%s", err, errOut)
	}
	var report stateaudit.Report
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("invalid json: %v\n%s", err, out)
	}
	var row *stateaudit.Row
	for i := range report.Rows {
		if report.Rows[i].SessionID == "t-1" {
			row = &report.Rows[i]
		}
	}
	if row == nil || row.Result != stateaudit.ResultUnverified || strings.Join(row.Reasons, ",") != "tmux_socket_unknown" {
		t.Fatalf("a session on an unknown tmux server is unverified: %+v", row)
	}
	if _, tmuxCalls := world.recorded(); len(tmuxCalls) != 0 {
		t.Fatalf("tmux was asked without knowing the daemon's server: %q", tmuxCalls)
	}
	if !strings.Contains(report.Sources["terminals"], "tmux socket unknown") {
		t.Fatalf("the report must say why tmux was not asked: %v", report.Sources)
	}
}

// assertAuditReadOnly is the proof at the wire level: the daemon is only asked
// to list sessions, each host only for its status and its screen, and tmux
// only on the daemon's socket, whether an exact AO session exists and for its
// pane.
func assertAuditReadOnly(t *testing.T, world *auditWorld, socket string) {
	t.Helper()
	requests, tmuxCalls := world.recorded()
	if want := []string{"GET /api/v1/sessions?active=true", "GET /api/v1/sessions?active=true"}; !slices.Equal(requests, want) {
		t.Fatalf("daemon requests = %q, want %q", requests, want)
	}
	// Every tmux command names its server, the machine's default included.
	named := socket
	if named == "" {
		named = "default"
	}
	onSocket := func(args ...string) []string {
		return append([]string{"-L", named}, args...)
	}
	var probes, captures int
	for _, call := range tmuxCalls {
		switch {
		case slices.Equal(call, onSocket("has-session", "-t", "=t-1")):
			probes++
		case slices.Equal(call, onSocket("capture-pane", "-e", "-t", "t-1", "-p", "-S", "-40")):
			captures++
		default:
			t.Fatalf("unexpected tmux command %q", call)
		}
	}
	if probes != 2 || captures != 1 {
		t.Fatalf("tmux calls = %q, want one exact probe per inventory and one capture", tmuxCalls)
	}
	if got := world.host.got(); string(got) != string([]byte{conpty.MsgStatusReq, conpty.MsgGetStyledOutputReq}) {
		t.Fatalf("pty-host requests = %v, want only a status probe and a screen read", got)
	}
}

func TestSessionAudit_SurfacesDaemonError(t *testing.T) {
	cfg := setConfigEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"code":"DAEMON_DRAINING","message":"daemon is draining"}`)
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	_, errOut, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "session", "audit", "--json")
	if err == nil || !strings.Contains(errOut+err.Error(), "DAEMON_DRAINING") {
		t.Fatalf("the daemon envelope must surface: %v\n%s", err, errOut)
	}
	if got := ExitCode(err); got != 1 {
		t.Fatalf("exit code = %d, want 1", got)
	}
}

func TestSessionAudit_RejectsArguments(t *testing.T) {
	_, _, err := executeCLI(t, Deps{}, "session", "audit", "demo-1")
	if err == nil {
		t.Fatal("session audit takes no arguments")
	}
	if got := ExitCode(err); got != 2 {
		t.Fatalf("exit code = %d, want 2 (usage): %v", got, err)
	}
}
