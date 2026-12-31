package httpd

import (
	"context"
	"errors"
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
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
)

type manualWorkerSource struct {
	muxOriginSource
	replaced atomic.Bool
}

func (s *manualWorkerSource) ProbeFencedRuntime(_ context.Context, ref ports.FencedRuntimeRef) ports.FencedProbeResult {
	if !s.replaced.Load() && ref.SessionID == "worker" && ref.Generation == "manual-claude-new" && ref.Handle.ID == "ptyhost-v1:worker" {
		return ports.FencedProbeResult{Liveness: ports.FencedAlive}
	}
	return ports.FencedProbeResult{Liveness: ports.FencedUnknown}
}

func TestManualClaudeMux(t *testing.T) {
	for _, name := range []string{"interactive", "wrong host", "browser", "working host", "wrong worker", "auth error", "launch failure", "replaced"} {
		t.Run(name, func(t *testing.T) {
			source := &manualWorkerSource{}
			mgr := terminal.NewManager(source, nil, discardLogger())
			defer mgr.Close()
			var calls atomic.Int32
			deps := APIDeps{HostID: "h1", OpenManualClaude: func(_ context.Context, id domain.SessionID, gen string, start bool) (ports.FencedRuntimeRef, error) {
				calls.Add(1)
				if id != "worker" || gen != "old" || !start {
					t.Errorf("unexpected launch input: %q %q %v", id, gen, start)
				}
				ref := ports.FencedRuntimeRef{SessionID: "worker", Generation: "manual-claude-new", Handle: ports.RuntimeHandle{ID: "ptyhost-v1:worker"}}
				switch name {
				case "wrong worker":
					ref.SessionID = "another"
				case "auth error":
					return ref, ports.ErrAgentAuthRequired
				case "launch failure":
					return ref, errors.New("private error text")
				}
				return ref, nil
			}}
			cfg := config.Config{HostRole: domain.HostRoleQAOnly}
			headers := make(http.Header)
			headers.Set("X-AO-Expected-Host-ID", "h1")
			headers.Set("X-AO-Terminal-Generation", "old")
			headers.Set("X-AO-Manual-Claude", "start")
			switch name {
			case "working host":
				cfg.HostRole = domain.HostRoleWorking
			case "wrong host":
				headers.Set("X-AO-Expected-Host-ID", "h2")
			case "browser":
				headers.Set("Origin", "app://renderer")
			}
			srv := httptest.NewServer(NewRouterWithControl(cfg, discardLogger(), mgr, deps, ControlDeps{}))
			defer srv.Close()
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/internal/manual-claude/worker/mux", &websocket.DialOptions{HTTPHeader: headers}) //nolint:bodyclose // handshake body is closed by the library
			if name == "wrong host" || name == "working host" || name == "browser" {
				if err == nil || calls.Load() != 0 {
					t.Fatal("untrusted caller started a worker")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = c.CloseNow() }()
			if name == "wrong worker" || name == "auth error" || name == "launch failure" {
				var frame struct{ Type, Error string }
				if err := wsjson.Read(ctx, c, &frame); err != nil || frame.Type != "error" || frame.Error == "" || strings.Contains(frame.Error, "private") || source.attached.Load() != 0 {
					t.Fatalf("unsafe launch outcome: %+v %v", frame, err)
				}
				return
			}
			readFrame(t, c, "system", "ready", time.Second)
			for _, id := range []string{"shellterm-fake", "ptyhost-v1:worker", "another", "worker"} {
				if err := wsjson.Write(ctx, c, terminalMuxFrame{Ch: "terminal", ID: id, Type: "open"}); err != nil {
					t.Fatal(err)
				}
			}
			if frame := readFrame(t, c, "terminal", "opened", time.Second); frame.ID != "worker" || source.attached.Load() != 1 {
				t.Fatal("foreign terminal opened")
			}
			source.replaced.Store(name == "replaced")
			if err := wsjson.Write(ctx, c, terminalMuxFrame{Ch: "terminal", ID: "worker", Type: "data", Data: "eA=="}); err != nil {
				t.Fatal(err)
			}
			if name == "replaced" {
				readFrame(t, c, "terminal", "error", time.Second)
			} else if frame := readFrame(t, c, "terminal", "data", time.Second); frame.ID != "worker" || frame.Data != "eA==" {
				t.Fatal("worker did not receive keystroke")
			}
		})
	}
}
