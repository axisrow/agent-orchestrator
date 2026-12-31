//go:build !windows

package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
)

// Run changes the process working directory and signal handlers. Exercise it
// in a child and block SQLite opening before any workers can start.
func TestStartupEnvironmentArchive(t *testing.T) {
	if os.Getenv("AO_TEST_STARTUP_ENV") == "1" {
		if err := Run(); err == nil || !strings.Contains(err.Error(), "open store:") {
			t.Fatalf("expected store refusal, got %v", err)
		}
		return
	}
	home := agentlaunch.RealUserHome()
	if home == "" {
		t.Skip("account home unavailable")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "ao.db"), 0700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestStartupEnvironmentArchive$")
	cmd.Env = []string{
		"AO_TEST_STARTUP_ENV=1", "AO_DATA_DIR=" + dir, "AO_RUN_FILE=" + filepath.Join(dir, "running.json"),
		"AO_PORT=3101", "HOME=/foreign-session", "PATH=/test/bin:/usr/bin", "UNRELATED=private-marker",
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("startup: %v: %s", err, out)
	}
	files, err := filepath.Glob(filepath.Join(dir, "logs", "daemon-*.log"))
	if err != nil || len(files) != 1 {
		t.Fatalf("daily logs: %v, %v", files, err)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	record := string(data)
	for _, want := range []string{"daemon environment", home, "path=/test/bin:/usr/bin", "home_repaired=true"} {
		if !strings.Contains(record, want) {
			t.Errorf("missing %q in %s", want, record)
		}
	}
	if strings.Contains(record, "private-marker") || strings.Contains(record, "/foreign-session") {
		t.Error("archive exposed unrelated or superseded environment values")
	}
}
