package httpd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/httpd/controllers"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
)

type passiveMuxOriginSource struct{ muxOriginSource }

func (s *passiveMuxOriginSource) AttachPassive(ctx context.Context, h ports.RuntimeHandle) (ports.Stream, error) {
	return s.Attach(ctx, h, 0, 0)
}

const testSSHShell = "shellterm-1234567890abcdef"

type sshShellFixture struct {
	controllers.ShellTerminalService
	available atomic.Bool
}

func (s *sshShellFixture) CanViewSSHShell(_ context.Context, handle string) bool {
	return s.available.Load() && handle == testSSHShell
}

func TestSSHShellProbeAndMuxHostFence(t *testing.T) {
	source := &passiveMuxOriginSource{}
	mgr := terminal.NewManager(source, nil, discardLogger())
	defer mgr.Close()
	svc := &sshShellFixture{}
	svc.available.Store(true)
	deps := APIDeps{HostID: "h1", ShellTerminals: svc}
	cfg := config.Config{HostRole: domain.HostRoleQAOnly}
	router := NewRouterWithControl(cfg, discardLogger(), mgr, deps, ControlDeps{})
	for _, tc := range []struct {
		name, host, handle, origin string
		role                       domain.HostRole
		status                     int
	}{
		{"allowed", "h1", testSSHShell, "", domain.HostRoleQAOnly, 200},
		{"foreign host", "h2", testSSHShell, "", domain.HostRoleQAOnly, 403},
		{"foreign shell", "h1", "shellterm-0000000000000000", "", domain.HostRoleQAOnly, 403},
		{"browser", "h1", testSSHShell, "app://renderer", domain.HostRoleQAOnly, 403},
		{"working host", "h1", testSSHShell, "", domain.HostRoleWorking, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1/internal/ssh-shell", nil)
			req.Header.Set("X-AO-Expected-Host-ID", tc.host)
			req.Header.Set("X-AO-QA-Shell-Handle", tc.handle)
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			rec := httptest.NewRecorder()
			h := router
			if tc.role == domain.HostRoleWorking {
				h = NewRouterWithControl(config.Config{HostRole: tc.role}, discardLogger(), mgr, deps, ControlDeps{})
			}
			h.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			if tc.status == 200 && strings.TrimSpace(rec.Body.String()) != `{"available":true}` {
				t.Fatal("probe leaks fields")
			}
		})
	}
	srv := httptest.NewServer(router)
	defer srv.Close()
	headers := http.Header{"X-AO-Expected-Host-Id": {"h1"}, "X-AO-Qa-Shell-Handle": {testSSHShell}}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dial := func() (*websocket.Conn, error) {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/internal/ssh-shell/mux", &websocket.DialOptions{HTTPHeader: headers}) //nolint:bodyclose // handshake body closed by library
		return c, err
	}
	svc.available.Store(false)
	if c, err := dial(); err == nil {
		_ = c.CloseNow()
		t.Fatal("expired shell attached")
	}
	svc.available.Store(true)
	c, err := dial()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	for _, id := range []string{"foreign", testSSHShell} {
		if err := wsjson.Write(ctx, c, map[string]any{"ch": "terminal", "type": "open", "id": id, "cols": 80, "rows": 24, "role": "primary", "force": true}); err != nil {
			t.Fatal(err)
		}
	}
	if f := readFrame(t, c, "terminal", "opened", time.Second); f.ID != testSSHShell || source.attached.Load() != 1 {
		t.Fatal("foreign shell attached")
	}
}

// Exercise the exact server transport directly: forbidden frames never reach
// the terminal manager, even if a caller bypasses the Desktop/CLI filter.
func TestSSHShellReadOnlyTransport(t *testing.T) {
	got := make(chan []map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.CloseNow() }()
		conn := readOnlyShellConn{terminalMuxConn: terminalMuxConn{c: c}, handle: testSSHShell}
		var result []map[string]any
		for i := 0; i < 2; i++ {
			var f map[string]any
			if err := conn.ReadJSON(r.Context(), &f); err != nil {
				return
			}
			result = append(result, f)
		}
		got <- result
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil) //nolint:bodyclose // handshake body closed by library
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	frames := []string{
		`{"ch":"terminal","type":"open","id":"other"}`,
		`{"ch":"sessions","type":"subscribe"}`,
		`{"ch":"terminal","type":"open","id":"` + testSSHShell + `","role":"primary","cols":65000,"rows":24,"force":true,"data":"private"}`,
		`{"ch":"terminal","type":"data","id":"` + testSSHShell + `","data":"forbidden"}`,
		`{"ch":"terminal","type":"resize","id":"` + testSSHShell + `","cols":55,"rows":24,"force":true}`,
		`{"ch":"system","type":"ping","data":"private"}`,
	}
	for _, raw := range frames {
		if err := wsjson.Write(ctx, c, json.RawMessage(raw)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case result := <-got:
		if len(result) != 2 || result[0]["role"] != "secondary" || result[0]["cols"] != nil || result[0]["force"] != nil || result[0]["data"] != nil || result[1]["type"] != "ping" || result[1]["data"] != nil {
			t.Fatalf("unsafe frames: %#v", result)
		}
	case <-ctx.Done():
		t.Fatal("timed out")
	}
}
