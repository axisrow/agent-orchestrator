package httpd

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/go-chi/chi/v5"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/ptyexec"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
)

func TestSSHInputPlatformScope(t *testing.T) {
	for _, tc := range []struct {
		os   string
		want bool
	}{{"linux", true}, {"windows", true}, {"darwin", false}, {"freebsd", false}, {"", false}} {
		if got := supportsSSHInputOS(tc.os); got != tc.want {
			t.Fatalf("platform %q: supported=%v, want %v", tc.os, got, tc.want)
		}
	}
}

func TestSSHInputGrantOneUseExpiryRevoke(t *testing.T) {
	now := time.Now()
	g := &sshInputGrants{}
	if _, _, ok := g.consume(t.Context(), "worker", "g1", "missing", now); ok {
		t.Fatal("default granted input")
	}
	grant := g.issue("worker", "g1", now)
	for _, pair := range [][2]string{{"other", "g1"}, {"worker", "g2"}} {
		if _, _, ok := g.consume(t.Context(), pair[0], pair[1], grant.GrantID, now); ok {
			t.Fatal("foreign grant")
		}
	}
	ctx, cancel, ok := g.consume(t.Context(), "worker", "g1", grant.GrantID, now)
	if !ok {
		t.Fatal("grant refused")
	}
	defer cancel()
	if _, _, ok := g.consume(t.Context(), "worker", "g1", grant.GrantID, now); ok {
		t.Fatal("reconnect reused grant")
	}
	g.revoke()
	if ctx.Err() == nil {
		t.Fatal("revoke left stream active")
	}
	expired := g.issue("worker", "g1", now.Add(-sshInputTTL))
	if _, _, ok := g.consume(t.Context(), "worker", "g1", expired.GrantID, now); ok {
		t.Fatal("expired grant accepted")
	}
	fresh := g.issue("worker", "g1", now)
	if _, _, ok := g.consume(t.Context(), "worker", "g1", grant.GrantID, now); ok {
		t.Fatal("old issuance consumed new consent")
	}
	if _, cancel, ok := g.consume(t.Context(), "worker", "g1", fresh.GrantID, now); !ok {
		t.Fatal("new consent refused")
	} else {
		cancel()
	}
}

type remoteInputSource struct {
	muxOriginSource
	replaced atomic.Bool
}

func (s *remoteInputSource) ProbeFencedRuntime(_ context.Context, ref ports.FencedRuntimeRef) ports.FencedProbeResult {
	if !s.replaced.Load() && ref.SessionID == "worker" && ref.Generation == "ordinary-g1" && ref.Handle.ID == "ptyhost-v1:worker" {
		return ports.FencedProbeResult{Liveness: ports.FencedAlive}
	}
	return ports.FencedProbeResult{Liveness: ports.FencedUnknown}
}

func TestSSHInputMuxOneExactGeneration(t *testing.T) {
	source := &remoteInputSource{}
	mgr := terminal.NewManager(source, nil, discardLogger())
	defer mgr.Close()
	// Existing test source probes this exact ref, and only this ref.
	deps := APIDeps{HostID: "h1", OpenRemoteInput: func(_ context.Context, id domain.SessionID, gen string) (ports.FencedRuntimeRef, error) {
		ref := ports.FencedRuntimeRef{SessionID: id, Generation: gen, Handle: ports.RuntimeHandle{ID: "ptyhost-v1:worker"}}
		if id != "worker" || gen != "ordinary-g1" || source.replaced.Load() {
			return ports.FencedRuntimeRef{}, context.Canceled
		}
		return ref, nil
	}}
	router := chi.NewRouter()
	mountSSHInput(router, mgr, deps)
	srv := httptest.NewServer(router)
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	headers := http.Header{"X-Ao-Expected-Host-Id": []string{"h1"}, "X-Ao-Terminal-Generation": []string{"ordinary-g1"}}
	connect := func(h http.Header, path string) (*websocket.Conn, error) {
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+path, &websocket.DialOptions{HTTPHeader: h})
		return c, err
	} //nolint:bodyclose
	path := "/internal/ssh-input/worker/mux"
	if c, err := connect(headers, path); err == nil {
		_ = c.CloseNow()
		t.Fatal("default input connection accepted")
	}
	post := func(host, origin, body string) int {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/internal/ssh-input", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-AO-Expected-Host-ID", host)
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			var grant sshInputGrant
			if json.NewDecoder(resp.Body).Decode(&grant) != nil {
				t.Fatal("grant decode")
			}
			headers.Set("X-AO-Input-Grant-ID", grant.GrantID)
		}
		return resp.StatusCode
	}
	body := `{"session":"worker","generation":"ordinary-g1"}`
	if post("h2", "", body) != http.StatusForbidden || post("h1", "app://renderer", body) != http.StatusForbidden {
		t.Fatal("untrusted grant caller")
	}
	if post("h1", "", body) != http.StatusOK {
		t.Fatal("local grant refused")
	}
	wrong := headers.Clone()
	wrong.Set("X-AO-Terminal-Generation", "stale")
	if c, err := connect(wrong, path); err == nil {
		_ = c.CloseNow()
		t.Fatal("stale accepted")
	}
	if c, err := connect(headers, "/internal/ssh-input/another/mux"); err == nil {
		_ = c.CloseNow()
		t.Fatal("foreign worker accepted")
	}
	c, err := connect(headers, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }()
	readFrame(t, c, "system", "ready", time.Second)
	for _, id := range []string{"another", "ptyhost-v1:worker", "worker"} {
		if err := wsjson.Write(ctx, c, terminalMuxFrame{Ch: "terminal", ID: id, Type: "open"}); err != nil {
			t.Fatal(err)
		}
	}
	if f := readFrame(t, c, "terminal", "opened", time.Second); f.ID != "worker" || source.attached.Load() != 1 {
		t.Fatal("foreign open")
	}
	if err := wsjson.Write(ctx, c, terminalMuxFrame{Ch: "terminal", ID: "worker", Type: "data", Data: "bg=="}); err != nil {
		t.Fatal(err)
	}
	if f := readFrame(t, c, "terminal", "data", time.Second); f.ID != "worker" || f.Data != "bg==" {
		t.Fatal("ordinary worker did not receive user input")
	}
	source.replaced.Store(true)
	if err := wsjson.Write(ctx, c, terminalMuxFrame{Ch: "terminal", ID: "worker", Type: "data", Data: "eQ=="}); err != nil {
		t.Fatal(err)
	}
	readFrame(t, c, "terminal", "error", time.Second)
	if other, err := connect(headers, path); err == nil {
		_ = other.CloseNow()
		t.Fatal("second connection reused grant")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodDelete, srv.URL+"/internal/ssh-input", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-AO-Expected-Host-ID", "h1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatal("revoke failed")
	}
}

// A real native PTY is started before granting input. The fixture is a harmless
// two-question prompt, not a provider; the same already-running PID handles both.
type nativeSSHInputSource struct {
	stream   ports.Stream
	attached atomic.Int32
}

func (s *nativeSSHInputSource) Attach(_ context.Context, handle ports.RuntimeHandle, _, _ uint16) (ports.Stream, error) {
	if handle.ID != "fixture" || s.attached.Add(1) != 1 {
		return nil, fmt.Errorf("not the original fixture")
	}
	return s.stream, nil
}
func (s *nativeSSHInputSource) IsAlive(_ context.Context, handle ports.RuntimeHandle) (bool, error) {
	return handle.ID == "fixture", nil
}
func (s *nativeSSHInputSource) ProbeFencedRuntime(_ context.Context, ref ports.FencedRuntimeRef) ports.FencedProbeResult {
	if ref.SessionID == "worker" && ref.Generation == "g1" && ref.Handle.ID == "fixture" {
		return ports.FencedProbeResult{Liveness: ports.FencedAlive}
	}
	return ports.FencedProbeResult{Liveness: ports.FencedUnknown}
}

func TestSSHInputNativeLinuxPromptSameProcess(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux remote terminal fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	stream, err := ptyexec.Spawn(ctx, []string{"/bin/sh", "-c", `printf 'START:%s\n' "$$"; printf 'QUESTION1\n'; read one; printf 'FIRST:%s:%s\n' "$$" "$one"; printf 'QUESTION2\n'; read two; printf 'SECOND:%s:%s\n' "$$" "$two"`}, nil, 24, 80)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	src := &nativeSSHInputSource{stream: stream}
	mgr := terminal.NewManager(src, nil, discardLogger())
	defer mgr.Close()
	ref := ports.FencedRuntimeRef{SessionID: "worker", Generation: "g1", Handle: ports.RuntimeHandle{ID: "fixture"}}
	deps := APIDeps{HostID: "h1", OpenRemoteInput: func(_ context.Context, id domain.SessionID, gen string) (ports.FencedRuntimeRef, error) {
		if id != ref.SessionID || gen != ref.Generation {
			return ports.FencedRuntimeRef{}, context.Canceled
		}
		return ref, nil
	}}
	router := chi.NewRouter()
	mountSSHInput(router, mgr, deps)
	srv := httptest.NewServer(router)
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/internal/ssh-input/worker/mux"
	headers := http.Header{"X-Ao-Expected-Host-Id": []string{"h1"}, "X-Ao-Terminal-Generation": []string{"g1"}}
	if c, _, e := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: headers}); e == nil {
		_ = c.CloseNow()
		t.Fatal("read-only default allowed an input connection")
	} //nolint:bodyclose
	if src.attached.Load() != 0 {
		t.Fatal("default attached a process")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/internal/ssh-input", strings.NewReader(`{"session":"worker","generation":"g1"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-AO-Expected-Host-ID", "h1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var grant sshInputGrant
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&grant) != nil {
		t.Fatal("could not issue host consent")
	}
	headers.Set("X-AO-Input-Grant-ID", grant.GrantID)
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }() //nolint:bodyclose
	readFrame(t, c, "system", "ready", time.Second)
	if err = wsjson.Write(ctx, c, terminalMuxFrame{Ch: "terminal", ID: "worker", Type: "open"}); err != nil {
		t.Fatal(err)
	}
	readFrame(t, c, "terminal", "opened", time.Second)
	var output strings.Builder
	until := func(marker string) {
		for !strings.Contains(output.String(), marker) {
			f := readFrame(t, c, "terminal", "data", 2*time.Second)
			b, err := base64.StdEncoding.DecodeString(f.Data)
			if err != nil {
				t.Fatal(err)
			}
			output.Write(b)
		}
	}
	until("QUESTION1")
	text := output.String()
	start := strings.Index(text, "START:")
	if start < 0 {
		t.Fatal("missing fixture PID")
	}
	pid := strings.TrimSpace(strings.SplitN(text[start+6:], "\n", 2)[0])
	if pid == "" {
		t.Fatal("empty fixture PID")
	}
	for _, step := range []struct{ input, marker string }{{"n\n", "FIRST:" + pid + ":n"}, {"y\n", "SECOND:" + pid + ":y"}} {
		if err = wsjson.Write(ctx, c, terminalMuxFrame{Ch: "terminal", ID: "worker", Type: "data", Data: base64.StdEncoding.EncodeToString([]byte(step.input))}); err != nil {
			t.Fatal(err)
		}
		until(step.marker)
	}
	if src.attached.Load() != 1 {
		t.Fatal("reopened rather than using original native fixture")
	}
}
