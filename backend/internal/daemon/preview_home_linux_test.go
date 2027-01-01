package daemon

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/agentlaunch"
)

func TestPreviewLaunchHome(t *testing.T) {
	preview := t.TempDir()
	profile := filepath.Join(preview, ".ao", "superao-qa-preview")
	// Stop at the first config check, before discovery or any daemon writes.
	t.Setenv("AO_PORT", "invalid")
	t.Setenv("HOME", preview)
	data, run := filepath.Join(profile, "data"), filepath.Join(profile, "running.json")
	t.Setenv("AO_DATA_DIR", data)
	t.Setenv("AO_RUN_FILE", run)
	t.Setenv("AO_QA_PREVIEW_HOME", preview)
	t.Cleanup(func() {
		// Restore ordinary startup behavior for other tests in this process.
		for _, key := range []string{"AO_QA_PREVIEW_HOME", "AO_DATA_DIR", "AO_RUN_FILE"} {
			if err := os.Unsetenv(key); err != nil {
				t.Error(err)
			}
		}
		if _, _, err := agentlaunch.RepairForeignHome(); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct {
		name, marker, data, run string
	}{
		{"missing marker", "", data, run},
		{"only run file", "", "", run},
		{"only data directory", "", data, ""},
		{"mismatched marker", t.TempDir(), data, run},
		{"foreign data", preview, t.TempDir(), run},
		{"foreign run file", preview, data, filepath.Join(t.TempDir(), "running.json")},
		{"marker alone", preview, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", preview)
			t.Setenv("AO_QA_PREVIEW_HOME", tc.marker)
			t.Setenv("AO_DATA_DIR", tc.data)
			t.Setenv("AO_RUN_FILE", tc.run)
			if err := Run(); err == nil || !strings.Contains(err.Error(), "refusing QA Preview") {
				t.Fatalf("expected refusal before config, got %v", err)
			}
			if os.Getenv("HOME") != preview {
				t.Fatal("refusal changed HOME")
			}
		})
	}

	t.Run("redirected profile", func(t *testing.T) {
		home := t.TempDir()
		if err := os.Symlink(t.TempDir(), filepath.Join(home, ".ao")); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("AO_QA_PREVIEW_HOME", home)
		t.Setenv("AO_DATA_DIR", filepath.Join(home, ".ao", "superao-qa-preview", "data"))
		t.Setenv("AO_RUN_FILE", filepath.Join(home, ".ao", "superao-qa-preview", "running.json"))
		if err := Run(); err == nil || !strings.Contains(err.Error(), "refusing QA Preview") {
			t.Fatalf("expected refusal before config, got %v", err)
		}
	})
	t.Run("development profile", func(t *testing.T) {
		t.Setenv("AO_DATA_DIR", filepath.Join(profile, "dev", "data"))
		t.Setenv("AO_RUN_FILE", filepath.Join(profile, "dev", "running.json"))
		if err := Run(); err == nil || !strings.Contains(err.Error(), "invalid AO_PORT") {
			t.Fatalf("expected isolated development launch to reach config, got %v", err)
		}
	})
	if err := Run(); err == nil || !strings.Contains(err.Error(), "invalid AO_PORT") {
		t.Fatalf("expected isolated launch to reach config, got %v", err)
	}
	if os.Getenv("HOME") != preview {
		t.Fatal("daemon lost Preview HOME")
	}
	t.Setenv("HOME", t.TempDir())
	env := map[string]string{}
	agentlaunch.StampSessionHome(env)
	override := map[string]string{"HOME": t.TempDir()}
	agentlaunch.StampSessionHome(override)
	if override["HOME"] != preview {
		t.Fatal("project HOME escaped Preview")
	}
	cmd := exec.Command("/bin/sh", "-c", "printf %s \"$HOME\"")
	cmd.Env = []string{"HOME=" + env["HOME"]}
	if out, err := cmd.Output(); err != nil || string(out) != preview {
		t.Fatalf("child HOME = %q, want %q (err %v)", out, preview, err)
	}
}
