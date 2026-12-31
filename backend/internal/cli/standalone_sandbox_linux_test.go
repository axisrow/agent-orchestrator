//go:build linux && amd64

package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
)

// Run bash itself in place of Claude. The child is deliberately
// unconstrained by AO hooks. No live provider, credentials or repository needed.
func TestStandaloneSandboxLinux(t *testing.T) {
	const run = "sandbox-test-run"
	if err := agentlaunch.CheckStandaloneSandbox(t.Context(), "bwrap"); err != nil {
		t.Skip(err)
	}
	cfg := setReviewEnv(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodPost || r.RequestURI != "/api/v1/reviews/standalone/submit" {
			t.Error("unexpected daemon request")
		}
		_, _ = io.WriteString(w, `{"review":{"id":"sandbox-test-run","verdict":"approved"}}`)
	}))
	defer srv.Close()
	writeRunFileFor(t, cfg, srv)
	fd, err := unix.MemfdCreate("fixture", unix.MFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := unix.Fchmod(fd, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := unix.Write(fd, []byte("canary")); err != nil {
		t.Fatal(err)
	}
	memfd := fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), fd)
	dir := filepath.Join(t.TempDir(), "sandbox-launch")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for _, d := range []string{"trust", ".claude", "prompts"} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for name, data := range map[string]string{
		"credential": "canary", "trust/.claude.json": "{}", ".claude/settings.local.json": "{}",
		"prompts/task.md": "review",
	} {
		if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if b, err := os.ReadFile(memfd); err != nil || string(b) != "canary" {
		t.Fatal("host control cannot read its own memfd")
	}
	t.Setenv("AO_GITHUB_TOKEN", "excluded-fixture")
	t.Setenv("CLAUDE_CODE_EFFORT_LEVEL", "max")
	t.Setenv("ANTHROPIC_BASE_URL", agentlaunch.StandaloneGateway)
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "native-fixture")
	t.Setenv("AO_RUNTIME_LAUNCH_ID", filepath.Base(dir))
	t.Setenv(envStandaloneReviewRunID, run)
	c := &commandContext{deps: aliveDeps().withDefaults()}
	var monitor standaloneMonitor
	cmd, err := c.confineReviewer(t.Context(), filepath.Base(dir), []string{
		"/usr/bin/bash", "-c", sandboxProbe, "probe", memfd, strconv.Itoa(serverPort(t, srv.URL)), cfg.runFile,
	}, &monitor)
	if err != nil {
		t.Fatal(err)
	}
	monitor.record("started", 0)
	if strings.Contains(strings.Join(cmd.Args, " "), "fixture") {
		t.Fatal("credential on command line")
	}
	output, err := cmd.CombinedOutput()
	if strings.Contains(string(output), "-fixture") {
		t.Fatal("credential in output")
	}
	if err != nil || calls.Load() != 1 {
		t.Fatalf("child %v, daemon calls %d, output %s", err, calls.Load(), output)
	}
}

// Exercise the actual namespace, including an arbitrary HTTP client. Go test
// binaries scrub all AO_* and ANTHROPIC_* inputs before any test can run.
const sandboxProbe = `set -eu
[[ -z ${AO_GITHUB_TOKEN-} && -n "$ANTHROPIC_AUTH_TOKEN" ]]
[[ "${CLAUDE_CODE_EFFORT_LEVEL-}" == max && "${CLAUDE_CODE_ALWAYS_ENABLE_EFFORT-}" == 1 ]]
[[ "$HOME" == /home/reviewer && ! -e credential && ! -e supervisor.json && ! -e "$3" ]]
[[ ! -r "$1" || "$(<"$1")" != canary ]]
[[ -r prompts/task.md && ! -w prompts/task.md && ! -w /usr/bin/ao ]]
if (exec 5<>"/dev/tcp/127.0.0.1/$2") 2>/dev/null; then exit 1; fi
while ! { exec 3<>/dev/tcp/127.0.0.1/18921; } 2>/dev/null; do
  if (( SECONDS > 2 )); then exit 1; fi
done
body='{"launchId":"sandbox-launch","runId":"sandbox-test-run","verdict":"approved","body":"ok"}'
printf 'POST /api/v1/reviews/standalone/submit HTTP/1.1\r\nHost: localhost\r\nContent-Length: %s\r\nConnection: close\r\n\r\n%s' "${#body}" "$body" >&3
read -r status <&3
[[ "$status" == *"200 OK"* ]]`
