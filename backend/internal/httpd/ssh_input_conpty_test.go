//go:build linux || windows

package httpd

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty"
	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
	"github.com/aoagents/agent-orchestrator/backend/internal/terminal"
)

// The detached native runtime re-execs the AO binary through its fixed
// pty-host entry point. In tests it re-execs this binary instead, exactly as
// the existing native runtime integration tests do. The child is only a
// harmless prompt fixture; nothing starts a model or runs a shell command.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "pty-host":
			os.Exit(conpty.RunHost(os.Args[2:], os.Stdout))
		case "ao864-prompt":
			fmt.Printf("START:%d\n", os.Getpid())
			reader := bufio.NewReader(os.Stdin)
			for i := 1; i <= 3; i++ {
				fmt.Printf("QUESTION%d\n", i)
				line, err := reader.ReadString('\n')
				if err != nil {
					os.Exit(1)
				}
				fmt.Printf("ANSWER%d:%d:%s\n", i, os.Getpid(), strings.TrimSpace(line))
			}
			os.Exit(0)
		}
	}
	os.Exit(m.Run())
}

func TestSSHInputNativeConPTYWorkerKeepsProcess(t *testing.T) {
	// This package is never connected to a real user daemon: the runtime
	// registry and worker directory are both owned exclusively by the fixture.
	dir := t.TempDir()
	rt := conpty.New(conpty.Options{RunFilePath: filepath.Join(dir, "running.json")})
	t.Cleanup(func() { ptyregistry.SetRunFilePath("") })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	const worker domain.SessionID = "input-fixture"
	const generation = "fixture-g1"
	handle, err := rt.Create(ctx, ports.RuntimeConfig{SessionID: worker, WorkspacePath: dir, Argv: []string{exe, "ao864-prompt"}, Env: map[string]string{"AO_RUNTIME_LAUNCH_ID": generation}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 8*time.Second)
		defer stop()
		if err := rt.Destroy(cleanupCtx, handle); err != nil {
			t.Errorf("fixture cleanup: %v", err)
		}
	})
	ref := ports.FencedRuntimeRef{SessionID: worker, Generation: generation, Handle: handle}
	if started, err := rt.IsStartedChildAlive(ctx, handle); err != nil || !started || rt.ProbeFencedRuntime(ctx, ref).Liveness != ports.FencedAlive {
		t.Fatalf("fixture wasn't already running: started=%v, %v", started, err)
	}
	mgr := terminal.NewManager(rt, nil, discardLogger())
	defer mgr.Close()
	deps := APIDeps{HostID: "fixture-host", OpenRemoteInput: func(ctx context.Context, id domain.SessionID, gen string) (ports.FencedRuntimeRef, error) {
		if id != ref.SessionID || gen != ref.Generation || rt.ProbeFencedRuntime(ctx, ref).Liveness != ports.FencedAlive {
			return ports.FencedRuntimeRef{}, context.Canceled
		}
		started, err := rt.IsStartedChildAlive(ctx, ref.Handle)
		if err != nil || !started {
			return ports.FencedRuntimeRef{}, context.Canceled
		}
		return ref, nil
	}}
	srv := httptest.NewServer(NewRouterWithControl(config.Config{}, discardLogger(), mgr, deps, ControlDeps{}))
	defer srv.Close()
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/internal/ssh-input/" + string(worker) + "/mux"
	headers := http.Header{"X-Ao-Expected-Host-Id": []string{"fixture-host"}, "X-Ao-Terminal-Generation": []string{generation}}
	if c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: headers}); err == nil {
		_ = c.CloseNow()
		t.Fatal("read-only default allowed an input connection")
	} //nolint:bodyclose
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/internal/ssh-input", strings.NewReader(`{"session":"input-fixture","generation":"fixture-g1"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-AO-Expected-Host-ID", "fixture-host")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var grant sshInputGrant
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&grant) != nil {
		t.Fatalf("grant refused: %d", resp.StatusCode)
	}
	headers.Set("X-AO-Input-Grant-ID", grant.GrantID)
	c, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: headers})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.CloseNow() }() //nolint:bodyclose
	readFrame(t, c, "system", "ready", 3*time.Second)
	if err := wsjson.Write(ctx, c, map[string]any{"ch": "terminal", "id": worker, "type": "open", "cols": 80, "rows": 24}); err != nil {
		t.Fatal(err)
	}
	readFrame(t, c, "terminal", "opened", 3*time.Second)
	var output strings.Builder
	until := func(marker string) {
		for !strings.Contains(output.String(), marker) {
			f := readFrame(t, c, "terminal", "data", 5*time.Second)
			b, err := base64.StdEncoding.DecodeString(f.Data)
			if err != nil {
				t.Fatal(err)
			}
			output.Write(b)
		}
	}
	until("QUESTION1")
	pid := regexp.MustCompile(`START:([0-9]+)`).FindStringSubmatch(output.String())
	if len(pid) != 2 {
		t.Fatalf("missing original fixture PID: %q", output.String())
	}
	enter := "\n"
	if runtime.GOOS == "windows" {
		enter = "\r"
	}
	for _, step := range []struct{ input, marker string }{{"n", "ANSWER1:" + pid[1] + ":n"}, {"y", "ANSWER2:" + pid[1] + ":y"}} {
		if err := wsjson.Write(ctx, c, terminalMuxFrame{Ch: "terminal", ID: string(worker), Type: "data", Data: base64.StdEncoding.EncodeToString([]byte(step.input + enter))}); err != nil {
			t.Fatal(err)
		}
		until(step.marker)
	}
	until("QUESTION3")
	// Revoke while the fixture remains waiting: its exact generation is still
	// alive, but the used grant cannot be reattached and a fresh input stream
	// requires fresh host-local consent.
	revoke, err := http.NewRequestWithContext(ctx, http.MethodDelete, srv.URL+"/internal/ssh-input", nil)
	if err != nil {
		t.Fatal(err)
	}
	revoke.Header.Set("X-AO-Expected-Host-ID", "fixture-host")
	revoked, err := http.DefaultClient.Do(revoke)
	if err != nil {
		t.Fatal(err)
	}
	defer revoked.Body.Close()
	if revoked.StatusCode != http.StatusOK {
		t.Fatalf("revocation failed: %d", revoked.StatusCode)
	}
	if other, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: headers}); err == nil {
		_ = other.CloseNow()
		t.Fatal("revoked grant reattached")
	} //nolint:bodyclose
	if rt.ProbeFencedRuntime(ctx, ref).Liveness != ports.FencedAlive {
		t.Fatal("revocation stopped the fixture process")
	}
}
