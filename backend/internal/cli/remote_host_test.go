package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
)

func TestRemoteHostCLIUsesLocalControlAPI(t *testing.T) {
	cfg := setConfigEnv(t)
	var requests []string
	enabled := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/mobile/") {
			requests = append(requests, r.Method+" "+r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/mobile/enable-lan-only":
			enabled = true
			_, _ = io.WriteString(w, `{"enabled":true,"hostId":"host-a","endpoints":[{"kind":"lan","host":"192.168.1.10","port":3011,"secure":false}],"password":"pairing-secret"}`)
		case "/api/v1/mobile/status":
			if enabled {
				_, _ = io.WriteString(w, `{"enabled":true,"hostId":"host-a","endpoints":[{"kind":"lan","host":"192.168.1.10","port":3011,"secure":false}],"password":"pairing-secret"}`)
			} else {
				_, _ = io.WriteString(w, `{"enabled":false,"hostId":"host-a"}`)
			}
		case "/api/v1/mobile/disable":
			enabled = false
			_, _ = io.WriteString(w, `{"enabled":false,"hostId":"host-a"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	for _, tc := range []struct {
		name, verb string
		requests   []string
		want       []string
		absent     string
	}{
		{"enable", "enable", []string{"POST /api/v1/mobile/enable-lan-only"}, []string{"host-a", "http://192.168.1.10:3011", "pairing-secret"}, ""},
		{"status", "status", []string{"GET /api/v1/mobile/status"}, []string{"host-a", "http://192.168.1.10:3011", "pairing-secret"}, ""},
		{"disable", "disable", []string{"POST /api/v1/mobile/disable"}, []string{"disabled"}, "pairing-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests = nil
			out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", tc.verb)
			if err != nil {
				t.Fatal(err)
			}
			if len(requests) != len(tc.requests) || strings.Join(requests, ",") != strings.Join(tc.requests, ",") {
				t.Fatalf("requests = %v, want %v", requests, tc.requests)
			}
			for _, want := range tc.want {
				if !strings.Contains(out, want) {
					t.Fatalf("output %q missing %q", out, want)
				}
			}
			if tc.absent != "" && strings.Contains(out, tc.absent) {
				t.Fatalf("output %q unexpectedly contains %q", out, tc.absent)
			}
		})
	}
}

func TestRemoteHostCLITunnelFromDisabledAndStatus(t *testing.T) {
	cfg := setConfigEnv(t)
	var requests []string
	enabled, ready, failed := false, false, false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/mobile/") {
			requests = append(requests, r.Method+" "+r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/mobile/enable-lan-only":
			enabled = true
			_, _ = io.WriteString(w, `{"enabled":true,"hostId":"host-a","password":"pairing-secret"}`)
		case "/api/v1/mobile/remote-access":
			_, _ = io.WriteString(w, `{"enabled":true,"hostId":"host-a","password":"pairing-secret","endpoints":[{"kind":"lan","host":"192.168.1.10","port":3011}],"tunnel":{"supported":true,"running":true,"ready":false}}`)
		case "/api/v1/mobile/status":
			if !enabled {
				_, _ = io.WriteString(w, `{"enabled":false,"hostId":"host-a"}`)
			} else if failed {
				_, _ = io.WriteString(w, `{"enabled":true,"hostId":"host-a","password":"pairing-secret","endpoints":[{"kind":"lan","host":"192.168.1.10","port":3011}],"tunnel":{"supported":true,"running":false,"ready":false,"hostname":"stale.trycloudflare.com","lastError":"connector exited"}}`)
			} else if ready {
				_, _ = io.WriteString(w, `{"enabled":true,"hostId":"host-a","password":"pairing-secret","endpoints":[{"kind":"lan","host":"192.168.1.10","port":3011},{"kind":"tunnel","host":"live.trycloudflare.com","port":443,"secure":true}],"tunnel":{"supported":true,"running":true,"ready":true,"hostname":"live.trycloudflare.com"}}`)
			} else {
				_, _ = io.WriteString(w, `{"enabled":true,"hostId":"host-a","password":"pairing-secret","endpoints":[{"kind":"lan","host":"192.168.1.10","port":3011}],"tunnel":{"supported":true,"running":true,"ready":false,"hostname":"unsettled.trycloudflare.com"}}`)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "enable", "--tunnel")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(requests, ","); got != "GET /api/v1/mobile/status,POST /api/v1/mobile/enable-lan-only,POST /api/v1/mobile/remote-access" {
		t.Fatalf("requests = %s", got)
	}
	for _, want := range []string{"pairing-secret", "Tunnel: starting", "Cloudflare terminates TLS", "no uptime guarantee"} {
		if !strings.Contains(out, want) {
			t.Fatalf("enable output %q missing %q", out, want)
		}
	}
	if strings.Contains(out, "unsettled.trycloudflare.com") {
		t.Fatalf("enable output advertised unsettled tunnel: %q", out)
	}

	ready = true
	out, _, err = executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "status")
	if err != nil || !strings.Contains(out, "https://live.trycloudflare.com:443") {
		t.Fatalf("ready tunnel status = %q, %v", out, err)
	}
	failed = true
	out, _, err = executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "status")
	if err != nil || !strings.Contains(out, "Tunnel unavailable: connector exited") || strings.Contains(out, "stale.trycloudflare.com") {
		t.Fatalf("failed tunnel status = %q, %v", out, err)
	}
}

func TestRemoteHostCLITunnelOnlyUsesLoopbackRoute(t *testing.T) {
	cfg := setConfigEnv(t)
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/mobile/") {
			requests = append(requests, r.Method+" "+r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true,"loopbackOnly":true,"hostId":"host-a","password":"pairing-secret","tunnel":{"supported":true,"running":true}}`)
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "enable", "--tunnel-only")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(requests, ","); got != "POST /api/v1/mobile/enable-tunnel-only" {
		t.Fatalf("tunnel-only requests = %s", got)
	}
	if !strings.Contains(out, "Tunnel: starting") || !strings.Contains(out, "pairing-secret") || strings.Contains(out, "http://") {
		t.Fatalf("tunnel-only output = %q", out)
	}
}

func TestRemoteHostCLITunnelRefusesLoopbackOnlyListener(t *testing.T) {
	cfg := setConfigEnv(t)
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/mobile/") {
			requests = append(requests, r.Method+" "+r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true,"loopbackOnly":true,"hostId":"host-a"}`)
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)
	_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "enable", "--tunnel")
	if err == nil || !strings.Contains(err.Error(), "disable") {
		t.Fatalf("wrong-mode CLI error = %v, want disable-first guidance", err)
	}
	if got := strings.Join(requests, ","); got != "GET /api/v1/mobile/status" {
		t.Fatalf("wrong-mode CLI requests = %s, want no mutation", got)
	}
}

func TestRemoteHostCLITunnelExistingListenerKeepsPassword(t *testing.T) {
	cfg := setConfigEnv(t)
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/mobile/") {
			requests = append(requests, r.Method+" "+r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"enabled":true,"hostId":"host-a","password":"existing-secret","tunnel":{"supported":false}}`)
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "enable", "--tunnel")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(requests, ","); got != "GET /api/v1/mobile/status,POST /api/v1/mobile/remote-access" {
		t.Fatalf("requests = %s, want no listener restart", got)
	}
	if !strings.Contains(out, "existing-secret") || !strings.Contains(out, "Tunnel unavailable: install cloudflared") {
		t.Fatalf("tunnel output = %q", out)
	}
}

func TestRemoteHostCLIRejectsArgsAndPreservesDaemonError(t *testing.T) {
	cfg := setConfigEnv(t)
	var requests []string
	statusError := false
	tunnelError := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/mobile/") {
			requests = append(requests, r.Method+" "+r.URL.Path)
		}
		switch {
		case r.URL.Path == "/api/v1/mobile/status" && statusError:
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"message":"status failed","code":"MOBILE_STATUS","requestId":"req-456"}`)
		case r.URL.Path == "/api/v1/mobile/status" && tunnelError:
			_, _ = io.WriteString(w, `{"enabled":true,"hostId":"host-a"}`)
		case r.URL.Path == "/api/v1/mobile/status":
			_, _ = io.WriteString(w, `{"enabled":false,"hostId":"host-a"}`)
		case r.URL.Path == "/api/v1/mobile/enable-lan-only":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"message":"listener failed","code":"MOBILE_ENABLE","requestId":"req-123"}`)
		case r.URL.Path == "/api/v1/mobile/remote-access":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"message":"tunnel failed","code":"MOBILE_REMOTE_ACCESS","requestId":"req-789"}`)
		}
	}))
	t.Cleanup(srv.Close)
	writeRunFileFor(t, cfg, srv)

	_, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "enable", "extra")
	if ExitCode(err) != 2 {
		t.Fatalf("extra argument exit code = %d, want 2: %v", ExitCode(err), err)
	}
	_, _, err = executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "enable")
	if err == nil || !strings.Contains(err.Error(), "listener failed (MOBILE_ENABLE) [request req-123]") {
		t.Fatalf("daemon error = %v, want request ID and code", err)
	}
	if got := strings.Join(requests, ","); got != "POST /api/v1/mobile/enable-lan-only" {
		t.Fatalf("requests = %v, want LAN-only enable", requests)
	}
	requests = nil
	statusError = true
	_, _, err = executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "status")
	if err == nil || !strings.Contains(err.Error(), "status failed (MOBILE_STATUS) [request req-456]") {
		t.Fatalf("status error = %v, want request ID and code", err)
	}
	if got := strings.Join(requests, ","); got != "GET /api/v1/mobile/status" {
		t.Fatalf("requests = %v, want status only", requests)
	}
	requests = nil
	statusError = false
	tunnelError = true
	_, _, err = executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }}, "remote-host", "enable", "--tunnel")
	if err == nil || !strings.Contains(err.Error(), "tunnel failed (MOBILE_REMOTE_ACCESS) [request req-789]") {
		t.Fatalf("tunnel error = %v, want request ID and code", err)
	}
	if got := strings.Join(requests, ","); got != "GET /api/v1/mobile/status,POST /api/v1/mobile/remote-access" {
		t.Fatalf("requests = %v, want existing listener and tunnel start", requests)
	}
}

func TestRemoteHostCLIHeadlessStartupHint(t *testing.T) {
	setConfigEnv(t)
	_, _, err := executeCLI(t, Deps{}, "remote-host", "enable")
	if err == nil || !strings.Contains(err.Error(), "ao daemon") {
		t.Fatalf("missing daemon error = %v, want headless startup hint", err)
	}
}

func terminalLines(lines ...string) string { return strings.Join(lines, "\n") + "\n" }

// terminalRead serves the identity probe and the s1 session. An empty session
// answers 404, as the daemon does for a session this host does not own.
func terminalRead(session, firstIdentity, laterIdentity string) (localRead, *int, *int) {
	probes, reads := 0, 0
	read := func(_ context.Context, method, path string, body, out any, headers map[string]string) error {
		if method != http.MethodGet || body != nil {
			return errors.New("unexpected mutation")
		}
		switch path {
		case "/api/v1/identity":
			probes++
			identity := firstIdentity
			if probes > 1 {
				identity = laterIdentity
			}
			return json.Unmarshal([]byte(identity), out)
		case "/api/v1/sessions/s1":
			reads++
			if headers["X-AO-Expected-Host-ID"] != "h1" {
				return errors.New("unqualified session read")
			}
			if session == "" {
				return apiResponseError{StatusCode: http.StatusNotFound}
			}
			return json.Unmarshal([]byte(session), out)
		}
		return errors.New("unexpected path " + path)
	}
	return read, &probes, &reads
}

// sessionBody is what GET /api/v1/sessions/{id} writes, built from the
// controller's own response type so the wire shape cannot drift from it.
func sessionBody(t *testing.T, id string, terminated bool, handle string) string {
	t.Helper()
	body, err := json.Marshal(controllers.SessionResponse{Session: controllers.SessionView{
		Session: domain.Session{
			SessionRecord:    domain.SessionRecord{ID: domain.SessionID(id), IsTerminated: terminated},
			TerminalHandleID: handle,
		},
	}})
	if err != nil {
		t.Fatalf("marshal session body: %v", err)
	}
	return string(body)
}

func TestRemoteTerminalHandle(t *testing.T) {
	live := sessionBody(t, "s1", false, "handle-secret")
	for _, tc := range []struct {
		name       string
		request    remoteTerminalRequest
		identities [2]string
		session    string
		want       string
		wantErr    error
		reads      int
	}{
		{"ok", remoteTerminalRequest{Session: "s1", ExpectHost: "h1"}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, live, "handle-secret", nil, 1},
		{"unpinned", remoteTerminalRequest{Session: "s1"}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, live, "handle-secret", nil, 1},
		{"other host", remoteTerminalRequest{Session: "s1", ExpectHost: "h2"}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, live, "", errTerminalHost, 0},
		{"host replaced", remoteTerminalRequest{Session: "s1", ExpectHost: "h1"}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h2","apiVersion":1}`}, live, "", errTerminalHost, 1},
		{"unsupported api", remoteTerminalRequest{Session: "s1"}, [2]string{`{"hostId":"h1","apiVersion":2}`, `{"hostId":"h1","apiVersion":2}`}, live, "", errTerminalHost, 0},
		{"not found", remoteTerminalRequest{Session: "s1"}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, "", "", errTerminalSession, 1},
		{"other session", remoteTerminalRequest{Session: "s1"}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, sessionBody(t, "s2", false, "handle-secret"), "", errTerminalSession, 1},
		{"terminated", remoteTerminalRequest{Session: "s1"}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, sessionBody(t, "s1", true, "handle-secret"), "", errTerminalTerminated, 1},
		{"exited child", remoteTerminalRequest{Session: "s1"}, [2]string{`{"hostId":"h1","apiVersion":1}`}, `{"session":{"id":"s1","isTerminated":false,"activity":{"state":"exited"},"terminalHandleId":"stale"}}`, "", errTerminalExited, 1},
		{"terminated exited child", remoteTerminalRequest{Session: "s1"}, [2]string{`{"hostId":"h1","apiVersion":1}`}, `{"session":{"id":"s1","isTerminated":true,"activity":{"state":"exited"},"terminalHandleId":"stale"}}`, "", errTerminalTerminated, 1},
		{"manual forbidden to viewers", remoteTerminalRequest{Session: "s1"}, [2]string{`{"hostId":"h1","apiVersion":1}`}, `{"session":{"id":"s1","terminalGeneration":"manual-claude-test","terminalHandleId":"private"}}`, "", errTerminalMissing, 1},
		{"no terminal", remoteTerminalRequest{Session: "s1"}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, sessionBody(t, "s1", false, ""), "", errTerminalMissing, 1},
		{"path in id", remoteTerminalRequest{Session: "../sessions", ExpectHost: "h1"}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, live, "", errTerminalRequest, 0},
		{"empty id", remoteTerminalRequest{}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, live, "", errTerminalRequest, 0},
		{"long id", remoteTerminalRequest{Session: strings.Repeat("a", 129)}, [2]string{`{"hostId":"h1","apiVersion":1}`, `{"hostId":"h1","apiVersion":1}`}, live, "", errTerminalRequest, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read, probes, reads := terminalRead(tc.session, tc.identities[0], tc.identities[1])
			handle, err := terminalHandle(t.Context(), tc.request, read)
			if handle != tc.want || !errors.Is(err, tc.wantErr) || *reads != tc.reads {
				t.Fatalf("handle=%q err=%v reads=%d, want %q %v %d", handle, err, *reads, tc.want, tc.wantErr, tc.reads)
			}
			// A live session is probed again before the caller may connect.
			wantProbes := 1
			if tc.wantErr == nil || (errors.Is(tc.wantErr, errTerminalHost) && tc.reads > 0) {
				wantProbes = 2
			} else if errors.Is(tc.wantErr, errTerminalRequest) {
				wantProbes = 0
			}
			if *probes != wantProbes {
				t.Fatalf("identity probes = %d, want %d", *probes, wantProbes)
			}
		})
	}
}

func TestRemoteTerminalClientFrames(t *testing.T) {
	for _, tc := range []struct {
		name   string
		line   string
		opened bool
		want   *muxFrame
	}{
		{"open rebuilds the handle and strips the role", `{"ch":"terminal","type":"open","id":"s1","cols":60000,"rows":24,"role":"secondary","data":"aGk="}`, false,
			&muxFrame{Ch: "terminal", ID: "handle-secret", Type: "open", Cols: terminalMaxGrid, Rows: 24}},
		{"open once", `{"ch":"terminal","type":"open","id":"s1","cols":80,"rows":24}`, true, nil},
		{"resize before open", `{"ch":"terminal","type":"resize","id":"s1","cols":100,"rows":30}`, false, nil},
		{"resize after open", `{"ch":"terminal","type":"resize","id":"s1","cols":100,"rows":30,"force":true}`, true,
			&muxFrame{Ch: "terminal", ID: "handle-secret", Type: "resize", Cols: 100, Rows: 30, Force: true}},
		{"close after open", `{"ch":"terminal","type":"close","id":"s1"}`, true, &muxFrame{Ch: "terminal", ID: "handle-secret", Type: "close"}},
		{"close before open", `{"ch":"terminal","type":"close","id":"s1"}`, false, nil},
		{"keystroke", `{"ch":"terminal","type":"data","id":"s1","data":"aGk="}`, true, nil},
		{"another handle", `{"ch":"terminal","type":"open","id":"handle-secret","cols":80,"rows":24}`, true, nil},
		{"session feed", `{"ch":"subscribe","type":"subscribe"}`, true, nil},
		{"ping", `{"ch":"system","type":"ping","data":"aGk="}`, false, &muxFrame{Ch: "system", Type: "ping"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opened := tc.opened
			got, ok := relayClientFrame([]byte(tc.line), "s1", "handle-secret", &opened, false)
			if !ok || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("frame=%+v ok=%v, want %+v", got, ok, tc.want)
			}
		})
	}
	for _, line := range []string{`{"ch":`, `not json`, `{"ch":"terminal","type":"open","id":"s1","cols":70000}`} {
		opened := false
		if _, ok := relayClientFrame([]byte(line), "s1", "handle-secret", &opened, false); ok {
			t.Fatalf("malformed frame %q accepted", line)
		}
	}
}

// fakeMuxStep is one daemon frame, served after `after` caller frames arrived.
type fakeMuxStep struct {
	after int
	frame muxFrame
}

type fakeMuxConn struct {
	steps  []fakeMuxStep
	writes chan muxFrame
	sent   []muxFrame
	closed bool
}

func newFakeMuxConn(steps ...fakeMuxStep) *fakeMuxConn {
	return &fakeMuxConn{steps: steps, writes: make(chan muxFrame, 64)}
}

func (f *fakeMuxConn) Read(ctx context.Context) (muxFrame, error) {
	for len(f.steps) > 0 {
		step := f.steps[0]
		for len(f.sent) < step.after {
			select {
			case frame := <-f.writes:
				f.sent = append(f.sent, frame)
			case <-ctx.Done():
				return muxFrame{}, ctx.Err()
			}
		}
		f.steps = f.steps[1:]
		if step.frame.Ch != "" {
			return step.frame, nil
		}
	}
	<-ctx.Done()
	return muxFrame{}, ctx.Err()
}

func (f *fakeMuxConn) Write(_ context.Context, frame muxFrame) error {
	f.writes <- frame
	return nil
}

func (f *fakeMuxConn) Close() error { f.closed = true; return nil }

func (f *fakeMuxConn) received() []muxFrame {
	for {
		select {
		case frame := <-f.writes:
			f.sent = append(f.sent, frame)
		default:
			return f.sent
		}
	}
}

func TestRemoteTerminalManualRequiresOptInAndPinnedIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, allowed, host, worker, generation string
		ok                                      bool
	}{
		{"disabled", "", "h1", "s1", "gen", false},
		{"wrong worker", "s1", "h1", "s2", "gen", false},
		{"wrong host", "s1", "h2", "s1", "gen", false},
		{"unpinned", "s1", "", "s1", "gen", false},
		{"no generation", "s1", "h1", "s1", "", false},
		{"scoped", "s1", "h1", "s1", "gen", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AO_QA_CLAUDE_WORKER", tc.allowed)
			read, _, reads := terminalRead("", `{"hostId":"h1","apiVersion":1}`, "")
			req := remoteTerminalRequest{ExpectHost: tc.host, Session: tc.worker, Manual: &manualClaudeTarget{Worker: tc.worker, Generation: tc.generation}}
			handle, err := terminalHandle(t.Context(), req, read)
			if (err == nil) != tc.ok || (tc.ok && handle != tc.worker) || *reads != 0 {
				t.Fatalf("manual selector = %q, %v, ordinary terminal reads = %d", handle, err, *reads)
			}
		})
	}
}

func TestRemoteTerminalManualRefusalIsNotSuccess(t *testing.T) {
	t.Setenv("AO_QA_CLAUDE_WORKER", "s1")
	read, _, _ := terminalRead("", `{"hostId":"h1","apiVersion":1}`, "")
	request := remoteTerminalRequest{ExpectHost: "h1", Manual: &manualClaudeTarget{Worker: "s1", Generation: "stale"}}
	refusal := muxFrame{Ch: "terminal", ID: "s1", Type: "error", Error: "worker changed"}
	conn := newFakeMuxConn(fakeMuxStep{frame: refusal})
	var out bytes.Buffer
	err := relayTerminal(t.Context(), strings.NewReader(""), bufio.NewWriter(&out), request, read,
		func(context.Context) (muxConn, error) { return conn, nil })
	var got muxFrame
	if !errors.Is(err, errTerminalUnavailable) || ExitCode(err) != 1 || json.Unmarshal(out.Bytes(), &got) != nil || got != refusal || len(conn.received()) != 0 {
		t.Fatalf("refusal = %+v, error = %v", got, err)
	}
}

func TestRemoteTerminalManualFiltersFrames(t *testing.T) {
	opened := false
	for _, tc := range []struct{ line, want string }{
		{`{"ch":"terminal","id":"w","type":"data","data":"eA=="}`, ""},
		{`{"ch":"terminal","id":"w","type":"open"}`, "open"},
		{`{"ch":"terminal","id":"other","type":"data","data":"eA=="}`, ""},
		{`{"ch":"subscribe","type":"subscribe"}`, ""},
		{`{"ch":"terminal","id":"w","type":"data","data":"eA==","role":"other","force":true}`, "data"},
		{`{"ch":"terminal","id":"w","type":"resize","cols":99,"rows":24}`, "resize"},
	} {
		frame, ok := relayClientFrame([]byte(tc.line), "w", "w", &opened, true)
		if !ok || (frame == nil) != (tc.want == "") || (frame != nil && (frame.Type != tc.want || frame.ID != "w" || frame.Role != "" || frame.Force)) {
			t.Fatalf("frame %+v, want %q", frame, tc.want)
		}
	}
}

func TestRemoteTerminalRelay(t *testing.T) {
	const identity = `{"hostId":"h1","apiVersion":1}`
	live := sessionBody(t, "s1", false, "handle-secret")
	for _, tc := range []struct {
		name     string
		request  remoteTerminalRequest
		session  string
		stdin    string
		steps    []fakeMuxStep
		dialed   bool
		wantOut  string
		wantSent []muxFrame
		wantErr  error
	}{
		{
			name:    "streams output and never forwards input",
			request: remoteTerminalRequest{Session: "s1", ExpectHost: "h1"},
			session: live,
			dialed:  true,
			stdin: terminalLines(
				`{"ch":"terminal","type":"open","id":"s1","cols":120,"rows":40}`,
				`{"ch":"terminal","type":"data","id":"s1","data":"aGk="}`,
				`{"ch":"terminal","type":"open","id":"handle-secret","cols":9,"rows":9}`,
				`{"ch":"subscribe","type":"subscribe"}`,
				`{"ch":"system","type":"ping"}`,
				`{"ch":"terminal","type":"resize","id":"s1","cols":100,"rows":30,"force":true}`,
				`{"ch":"terminal","type":"close","id":"s1"}`,
			),
			steps: []fakeMuxStep{
				{1, muxFrame{Ch: "terminal", ID: "handle-secret", Type: "opened"}},
				{0, muxFrame{Ch: "terminal", ID: "another-session", Type: "data", Data: "bm8="}},
				{0, muxFrame{Ch: "sessions", Type: "snapshot"}},
				{0, muxFrame{Ch: "system", Type: "pong"}},
				{4, muxFrame{Ch: "terminal", ID: "handle-secret", Type: "resize", Cols: 100, Rows: 30}},
				{0, muxFrame{Ch: "terminal", ID: "handle-secret", Type: "exited"}},
			},
			wantOut: terminalLines(
				`{"ch":"system","type":"ready"}`,
				`{"ch":"terminal","id":"s1","type":"opened"}`,
				`{"ch":"system","type":"pong"}`,
				`{"ch":"terminal","id":"s1","type":"resize","cols":100,"rows":30}`,
				`{"ch":"terminal","id":"s1","type":"exited"}`,
			),
			wantSent: []muxFrame{
				{Ch: "terminal", ID: "handle-secret", Type: "open", Cols: 120, Rows: 40},
				{Ch: "system", Type: "ping"},
				{Ch: "terminal", ID: "handle-secret", Type: "resize", Cols: 100, Rows: 30, Force: true},
				{Ch: "terminal", ID: "handle-secret", Type: "close"},
			},
		},
		{
			name:    "malformed caller frame ends the stream",
			request: remoteTerminalRequest{Session: "s1"},
			session: live,
			dialed:  true,
			stdin: terminalLines(
				`{"ch":"terminal","type":"open","id":"s1","cols":80,"rows":24}`,
				`{"ch":"terminal","type":"data","id":"s1","data":`,
			),
			steps:   []fakeMuxStep{{1, muxFrame{Ch: "terminal", ID: "handle-secret", Type: "opened"}}},
			wantOut: terminalLines(`{"ch":"system","type":"ready"}`, `{"ch":"terminal","id":"s1","type":"opened"}`),
			wantSent: []muxFrame{
				{Ch: "terminal", ID: "handle-secret", Type: "open", Cols: 80, Rows: 24},
			},
		},
		{
			name:    "unknown session",
			request: remoteTerminalRequest{Session: "s1"},
			wantOut: terminalLines(`{"ch":"terminal","id":"s1","type":"error","error":"session not found on this host"}`),
			wantErr: errTerminalSession,
		},
		{
			name:    "exited agent preserves session and refuses dial",
			request: remoteTerminalRequest{Session: "s1"},
			session: `{"session":{"id":"s1","isTerminated":false,"activity":{"state":"exited"},"terminalHandleId":"stale"}}`,
			stdin:   terminalLines(`{"ch":"terminal","type":"open","id":"s1","cols":80,"rows":24}`, `{"ch":"terminal","type":"data","id":"s1","data":"aGk="}`),
			wantOut: terminalLines(`{"ch":"terminal","id":"s1","type":"error","error":"agent process exited; session is preserved"}`),
			wantErr: errTerminalExited,
		},
		{
			name:    "terminated exited session refuses dial",
			request: remoteTerminalRequest{Session: "s1"},
			session: `{"session":{"id":"s1","isTerminated":true,"activity":{"state":"exited"},"terminalHandleId":"stale"}}`,
			wantOut: terminalLines(`{"ch":"terminal","id":"s1","type":"error","error":"session is terminated"}`),
			wantErr: errTerminalTerminated,
		},
		{
			name:    "replaced host",
			request: remoteTerminalRequest{Session: "s1", ExpectHost: "h2"},
			wantOut: terminalLines(`{"ch":"terminal","id":"s1","type":"error","error":"unexpected AO host or API version"}`),
			wantErr: errTerminalHost,
		},
		{
			name:    "daemon unreachable",
			request: remoteTerminalRequest{Session: "s1"},
			session: live,
			dialed:  true,
			wantOut: terminalLines(`{"ch":"terminal","id":"s1","type":"error","error":"terminal unavailable"}`),
			wantErr: errTerminalUnavailable,
		},
		{
			name:    "invalid session",
			request: remoteTerminalRequest{Session: "../sessions"},
			wantOut: terminalLines(`{"ch":"terminal","type":"error","error":"invalid terminal request"}`),
			wantErr: errTerminalRequest,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read, _, _ := terminalRead(tc.session, identity, identity)
			conn := newFakeMuxConn(tc.steps...)
			// The caller keeps stdin open: only the daemon or a malformed frame may end these relays.
			in, feed := io.Pipe()
			go func() {
				_, _ = io.WriteString(feed, tc.stdin)
			}()
			dialed := false
			var out bytes.Buffer
			err := relayTerminal(t.Context(), in, bufio.NewWriter(&out), tc.request, read, func(context.Context) (muxConn, error) {
				dialed = true
				if errors.Is(tc.wantErr, errTerminalUnavailable) {
					return nil, errors.New("dial tcp 127.0.0.1:4317: private detail")
				}
				return conn, nil
			})
			_ = feed.Close()
			if got := out.String(); got != tc.wantOut {
				t.Fatalf("stdout =\n%s\nwant\n%s", got, tc.wantOut)
			}
			if !errors.Is(err, tc.wantErr) || dialed != tc.dialed {
				t.Fatalf("err=%v dialed=%v, want %v %v", err, dialed, tc.wantErr, tc.dialed)
			}
			if got := conn.received(); !reflect.DeepEqual(got, tc.wantSent) || (tc.steps != nil && !conn.closed) {
				t.Fatalf("daemon frames=%+v closed=%v, want %+v", got, conn.closed, tc.wantSent)
			}
			if strings.Contains(out.String(), "handle-secret") || strings.Contains(out.String(), "private detail") {
				t.Fatal("stdout leaked a runtime handle or a daemon detail")
			}
		})
	}
}

type relayMuxConn struct {
	c        *websocket.Conn
	onOutput func(muxFrame)
}

func (a relayMuxConn) ReadJSON(ctx context.Context, v any) error { return wsjson.Read(ctx, a.c, v) }
func (a relayMuxConn) WriteJSON(ctx context.Context, v any) error {
	err := wsjson.Write(ctx, a.c, v)
	if data, marshalErr := json.Marshal(v); marshalErr == nil {
		var frame muxFrame
		_ = json.Unmarshal(data, &frame)
		a.onOutput(frame)
	}
	return err
}
func (a relayMuxConn) Ping(ctx context.Context) error { return a.c.Ping(ctx) }
func (a relayMuxConn) Close(reason string) error {
	return a.c.Close(websocket.StatusNormalClosure, reason)
}

type relaySource struct{ stream *relayStream }

func (s relaySource) IsAlive(context.Context, ports.RuntimeHandle) (bool, error) { return true, nil }
func (s relaySource) Attach(context.Context, ports.RuntimeHandle, uint16, uint16) (ports.Stream, error) {
	return s.stream, nil
}

// relayStream stands in for the session PTY the daemon's terminal manager
// attaches to: it yields its output, records what reaches the PTY, and ends
// like an exited agent once exit closes.
type relayStream struct {
	exit    chan struct{}
	resized chan [2]uint16
	mu      sync.Mutex
	pending []byte
	input   []byte
}

func (s *relayStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	n := copy(p, s.pending)
	s.pending = s.pending[n:]
	s.mu.Unlock()
	if n > 0 {
		return n, nil
	}
	<-s.exit
	return 0, ports.ErrRuntimeProcessExited
}

func (s *relayStream) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.input = append(s.input, p...)
	return len(p), nil
}

func (s *relayStream) Resize(rows, cols uint16) error {
	select {
	case s.resized <- [2]uint16{rows, cols}:
	default:
	}
	return nil
}

func (s *relayStream) Close() error { return nil }

func TestRemoteHostCLITerminalStreamsRealMux(t *testing.T) {
	const identity = `{"hostId":"h1","apiVersion":1}`
	// The daemon's own body, plus a field the relay must never repeat.
	session := strings.Replace(sessionBody(t, "s1", false, "handle-secret"), `{"session":{`, `{"session":{"prompt":"private",`, 1)
	for _, oversized := range []bool{false, true} {
		name := "attaches through the terminal manager"
		if oversized {
			name = "reads a frame above the websocket client default"
		}
		t.Run(name, func(t *testing.T) {
			cfg := setConfigEnv(t)
			payload := []byte("abc")
			if oversized {
				payload = bytes.Repeat([]byte("x"), 400<<10)
			}
			stream := &relayStream{exit: make(chan struct{}), resized: make(chan [2]uint16, 16)}
			mgr := terminal.NewManager(relaySource{stream: stream}, nil, nil)
			t.Cleanup(mgr.Close)
			output := make(chan struct{}, 16)
			var sessionHeaders []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/identity":
					_, _ = io.WriteString(w, identity)
				case "/api/v1/sessions/s1":
					sessionHeaders = append(sessionHeaders, r.Header.Get("X-AO-Expected-Host-ID"))
					_, _ = io.WriteString(w, session)
				case "/mux":
					if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
						http.Error(w, "browser-like caller", http.StatusForbidden)
						return
					}
					c, err := websocket.Accept(w, r, nil)
					if err != nil {
						return
					}
					defer c.CloseNow()
					if oversized {
						// coder/websocket reads at most 32 KiB per message unless the caller raises the limit.
						if _, _, err := c.Read(r.Context()); err != nil {
							return
						}
						_ = wsjson.Write(r.Context(), c, muxFrame{Ch: "terminal", ID: "handle-secret", Type: "data", Data: base64.StdEncoding.EncodeToString(payload)})
						_ = c.Close(websocket.StatusNormalClosure, "sent")
						return
					}
					stream.mu.Lock()
					stream.pending = append(stream.pending, payload...)
					stream.mu.Unlock()
					mgr.Serve(r.Context(), relayMuxConn{c: c, onOutput: func(frame muxFrame) {
						if frame.Type == "data" {
							select {
							case output <- struct{}{}:
							default:
							}
						}
					}})
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			writeRunFileFor(t, cfg, srv)

			stdin, feed := io.Pipe()
			done := make(chan string, 1)
			go func() {
				out, _, err := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }, In: stdin}, "remote-host", "terminal")
				if err != nil {
					out += "error: " + err.Error() + "\n"
				}
				done <- out
			}()
			for _, line := range []string{
				`{"session":"s1","expectHost":"h1"}`,
				`{"ch":"terminal","type":"open","id":"s1","cols":120,"rows":40}`,
				`{"ch":"terminal","type":"data","id":"s1","data":"aGk="}`,
			} {
				if _, err := io.WriteString(feed, line+"\n"); err != nil {
					t.Fatal(err)
				}
			}
			deadline := time.After(15 * time.Second)
			if !oversized {
				select {
				case <-output:
				case <-deadline:
					t.Fatal("the daemon never streamed the session output")
				}
				if _, err := io.WriteString(feed, `{"ch":"terminal","type":"resize","id":"s1","cols":100,"rows":30}`+"\n"); err != nil {
					t.Fatal(err)
				}
				for applied := false; !applied; {
					select {
					case grid := <-stream.resized:
						applied = grid == [2]uint16{30, 100}
					case <-deadline:
						t.Fatal("the daemon never applied the viewer's grid")
					}
				}
				close(stream.exit)
			}
			var out string
			select {
			case out = <-done:
			case <-deadline:
				t.Fatal("the relay did not finish")
			}
			_ = feed.Close()
			if strings.HasPrefix(out, "error: ") {
				t.Fatal(out)
			}
			if got := strings.Join(sessionHeaders, ","); got != "h1" {
				t.Fatalf("session reads = %q, want the pinned host", got)
			}
			stream.mu.Lock()
			input := string(stream.input)
			stream.mu.Unlock()
			if input != "" {
				t.Fatalf("keystrokes %q reached the session PTY", input)
			}
			got := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
			if got[0] != `{"ch":"system","type":"ready"}` {
				t.Fatalf("first frame = %q, want ready", got[0])
			}
			var size int
			for _, line := range got[1:] {
				var frame muxFrame
				if err := json.Unmarshal([]byte(line), &frame); err != nil {
					t.Fatalf("frame %q: %v", line, err)
				}
				raw, err := base64.StdEncoding.DecodeString(frame.Data)
				if err != nil || frame.ID != "s1" {
					t.Fatalf("frame %q does not name the requested session: %v", line, err)
				}
				size += len(raw)
			}
			if size != len(payload) {
				t.Fatalf("streamed %d of %d bytes:\n%.300s", size, len(payload), out)
			}
			if !oversized {
				want := []string{
					`{"ch":"terminal","id":"s1","type":"data","data":"YWJj"}`,
					`{"ch":"terminal","id":"s1","type":"exited"}`,
					`{"ch":"terminal","id":"s1","type":"opened"}`,
					`{"ch":"terminal","id":"s1","type":"resize","cols":100,"rows":30}`,
					`{"ch":"terminal","id":"s1","type":"resize","cols":120,"rows":40}`,
				}
				sort.Strings(want)
				rest := append([]string(nil), got[1:]...)
				sort.Strings(rest)
				if !reflect.DeepEqual(rest, want) {
					t.Fatalf("frames =\n%s", out)
				}
			}
		})
	}
}

func TestRemoteHostCLITerminalRefusesMalformedRequest(t *testing.T) {
	setConfigEnv(t)
	for _, input := range []string{"", "garbage\n", `{"session":"s1"}` + strings.Repeat(" ", 64<<10) + "\n"} {
		var out, errOut bytes.Buffer
		cmd := NewRootCommand(Deps{In: strings.NewReader(input), Out: &out, Err: &errOut})
		cmd.SetArgs([]string{"remote-host", "terminal"})
		err := cmd.Execute()
		var usage usageError
		if !errors.As(err, &usage) || out.Len() != 0 {
			t.Fatalf("input of %d bytes: err=%v stdout=%q, want a usage error before any output", len(input), err, out.String())
		}
	}
}

// terminalSessions answers session reads the way the daemon's service does.
type terminalSessions struct {
	controllers.SessionService
	session domain.Session
	err     error
}

func (f *terminalSessions) Get(context.Context, domain.SessionID) (domain.Session, error) {
	return f.session, f.err
}

// The daemon answers GET /api/v1/sessions/{id} with a { session } body. This
// runs through the real router and controller, so a fixture written by hand
// cannot hide a change to that shape again.
func TestRemoteHostCLITerminalReadsRealSessionEnvelope(t *testing.T) {
	for _, tc := range []struct {
		name, handle, want         string
		terminated, exited, absent bool
	}{
		{"live session", "handle-secret", "terminal unavailable", false, false, false},
		{"terminated session", "handle-secret", "session is terminated", true, false, false},
		{"exited agent", "stale", "agent process exited; session is preserved", false, true, false},
		{"terminated exited session", "stale", "session is terminated", true, true, false},
		{"session without a terminal", "", "session has no terminal", false, false, false},
		{"unknown session", "", "session not found on this host", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setConfigEnv(t)
			sessions := &terminalSessions{session: domain.Session{
				SessionRecord:    domain.SessionRecord{ID: "s1", IsTerminated: tc.terminated},
				TerminalHandleID: tc.handle,
			}}
			if tc.exited {
				sessions.session.SessionRecord.Activity = domain.Activity{State: domain.ActivityExited}
			}
			if tc.absent {
				sessions.err = errors.New("session not found")
			}
			startDriftTestDaemon(t, sessions, &fakeProjectManager{}, "h1")
			// This daemon serves no terminal mux, so a resolved session ends at the dial.
			out, _, _ := executeCLI(t, Deps{ProcessAlive: func(int) bool { return true }, In: strings.NewReader(`{"session":"s1","expectHost":"h1"}` + "\n")}, "remote-host", "terminal")
			if want := `{"ch":"terminal","id":"s1","type":"error","error":"` + tc.want + `"}` + "\n"; out != want {
				t.Fatalf("output = %q, want %q", out, want)
			}
		})
	}
}
