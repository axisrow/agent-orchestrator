package httpd

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
)

type sshShellInputFixture struct {
	sshShellFixture
	generation string
	source     *muxOriginSource
}

func (s *sshShellInputFixture) SSHShellInputGeneration(ctx context.Context, h string) string {
	if s.CanViewSSHShell(ctx, h) {
		return s.generation
	}
	return ""
}
func (s *sshShellInputFixture) SSHShellInputAlive(ctx context.Context, ref ports.FencedRuntimeRef) bool {
	return s.CanViewSSHShell(ctx, ref.Handle.ID) && string(ref.SessionID) == ref.Handle.ID && ref.Generation == s.generation
}
func (s *sshShellInputFixture) AttachSSHShellInput(ctx context.Context, ref ports.FencedRuntimeRef) (ports.Stream, error) {
	if !s.SSHShellInputAlive(ctx, ref) {
		return nil, ports.ErrRuntimeProbeInconclusive
	}
	return s.source.Attach(ctx, ref.Handle, 0, 0)
}

func TestSSHShellInputMuxBoundHumanFrames(t *testing.T) {
	generic := &muxOriginSource{}
	source := &muxOriginSource{}
	mgr := terminal.NewManager(generic, nil, discardLogger())
	defer mgr.Close()
	gen := domain.StandaloneShellInputGeneration(testSSHShell, "run", time.Unix(100, 0))
	svc := &sshShellInputFixture{generation: gen, source: source}
	svc.available.Store(true)
	srv := httptest.NewServer(sshShellInputMux(mgr, APIDeps{HostID: "h1", ShellTerminals: svc}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	headers := http.Header{"X-Ao-Expected-Host-Id": {"h1"}, "X-Ao-Qa-Shell-Handle": {testSSHShell}, "X-Ao-Shell-Generation": {gen}}
	dial := func(h http.Header) (*websocket.Conn, error) {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), &websocket.DialOptions{HTTPHeader: h}) //nolint:bodyclose // websocket owns handshake response
		return c, err
	}
	for _, pair := range [][2]string{{"X-AO-Expected-Host-ID", "h2"}, {"X-AO-QA-Shell-Handle", "shellterm-0000000000000000"}, {"X-AO-Shell-Generation", "shell-input-" + strings.Repeat("0", 64)}, {"Origin", "app://renderer"}} {
		bad := headers.Clone()
		bad.Set(pair[0], pair[1])
		if c, err := dial(bad); err == nil {
			_ = c.CloseNow()
			t.Fatalf("untrusted %s accepted", pair[0])
		}
	}
	c, err := dial(headers)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	var ready map[string]string
	if err := wsjson.Read(ctx, c, &ready); err != nil || ready["ch"] != "system" || ready["type"] != "ready" || ready["generation"] != gen {
		t.Fatalf("invalid ready: %v %v", ready, err)
	}
	send := func(typ, id, data string) {
		t.Helper()
		if err := wsjson.Write(ctx, c, map[string]any{"ch": "terminal", "type": typ, "id": id, "data": data, "cols": 100, "rows": 40, "force": true}); err != nil {
			t.Fatal(err)
		}
	}
	send("data", testSSHShell, "eQ==")
	send("open", "foreign", "")
	send("open", testSSHShell, "")
	if f := readFrame(t, c, "terminal", "opened", time.Second); f.ID != testSSHShell {
		t.Fatal("wrong shell opened")
	}
	send("open", testSSHShell, "")
	send("resize", testSSHShell, "")
	send("data", "foreign", "eQ==")
	for _, value := range []string{"first", "second"} {
		encoded := base64.StdEncoding.EncodeToString([]byte(value))
		send("data", testSSHShell, encoded)
		f := readFrame(t, c, "terminal", "data", time.Second)
		if f.ID != testSSHShell || f.Data != encoded {
			t.Fatalf("unexpected input echo: %+v", f)
		}
	}
	if generic.attached.Load() != 0 || source.attached.Load() != 1 {
		t.Fatal("generic or repeated attachment")
	}
	svc.available.Store(false)
	send("data", testSSHShell, "eQ==")
	if f := readFrame(t, c, "terminal", "error", time.Second); f.ID != testSSHShell {
		t.Fatal("invalid lifetime refused wrong shell")
	}
}
