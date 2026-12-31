package grok

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

func TestGrokSymlinkLaunchAndRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fixture")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, ".grok", "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(bin, "grok")
	script := `#!/bin/sh
[ "$1" = "--no-auto-update" ] || exit 3
case "$2" in
--version) echo "grok $TEST_VERSION (public release 1.0.116)" ;;
--help) echo "Grok Build --permission-mode --resume --rules --no-alt-screen $TEST_SANDBOX models" ;;
usage) [ "$TEST_USAGE" != "offline" ] || exit 1; echo "$TEST_USAGE" ;;
models) echo "$TEST_AUTH"; echo "Available models: grok";;
--no-alt-screen) [ "$3 $4" = "--sandbox enabled" ] || exit 2
if [ "$5" = "-r" ]; then echo "resume $6"; else read task; echo "task $task"; fi ;;
*) exit 4 ;;
esac
`
	if err := os.WriteFile(file, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "grok")
	if err := os.Symlink(file, link); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("PATH", dir)
	t.Setenv("XAI_API_KEY", "")
	t.Setenv("GROK_DEPLOYMENT_KEY", "")
	t.Setenv("TEST_SANDBOX", "--sandbox")
	ctx := context.Background()
	for _, version := range []string{"1.0.116", "2.0.25"} {
		t.Setenv("TEST_VERSION", version)
		path, got, err := New().InstalledVersion(ctx)
		if err != nil || got != version || path != link {
			t.Fatalf("path %q version %q error %v", path, got, err)
		}
	}
	for _, auth := range []string{"You are not authenticated.", "", "You are authenticated via XAI_API_KEY (environment variable)."} {
		t.Setenv("TEST_AUTH", auth)
		if _, err := New().GetLaunchCommand(ctx, ports.LaunchConfig{}); err == nil {
			t.Fatal("unconfirmed login allowed")
		}
	}
	t.Setenv("TEST_AUTH", "You are logged in with a Grok account.")
	for _, usage := range []string{"offline", "", "{}", `{"authenticated":false,"limit":100}`, `{"error":"unavailable"}`} {
		t.Setenv("TEST_USAGE", usage)
		if status, err := New().AuthStatus(ctx); err != nil || status != ports.AgentAuthStatusConfigured {
			t.Fatalf("unverified account %v %v", status, err)
		}
		if _, err := New().GetLaunchCommand(ctx, ports.LaunchConfig{}); !errors.Is(err, ports.ErrAgentAuthRequired) || !strings.Contains(err.Error(), "plan unconfirmed") {
			t.Fatal(err)
		}
	}
	t.Setenv("TEST_USAGE", `{"limit":100}`)
	cmd, err := New().GetLaunchCommand(ctx, ports.LaunchConfig{})
	if err != nil {
		t.Fatal(err)
	}
	run := exec.CommandContext(ctx, cmd[0], cmd[1:]...)
	run.Stdin = strings.NewReader("synthetic\n")
	if out, err := run.Output(); err != nil || string(out) != "task synthetic\n" {
		t.Fatalf("task %s: %v", out, err)
	}
	restore, ok, err := New().GetRestoreCommand(ctx, ports.RestoreConfig{Session: ports.SessionRef{Metadata: map[string]string{ports.MetadataKeyAgentSessionID: "isolated-id"}}})
	if !ok || err != nil {
		t.Fatal(err)
	}
	if out, err := exec.CommandContext(ctx, restore[0], restore[1:]...).Output(); err != nil || string(out) != "resume isolated-id\n" {
		t.Fatalf("resume %s: %v", out, err)
	}
	t.Setenv("TEST_SANDBOX", "")
	if _, err := New().GetLaunchCommand(ctx, ports.LaunchConfig{}); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("sandbox: %v", err)
	}
	t.Setenv("TEST_VERSION", "3.0.0")
	if _, err := New().ResolveBinary(ctx); !errors.Is(err, ErrIncompatible) {
		t.Fatalf("identity: %v", err)
	}
}
