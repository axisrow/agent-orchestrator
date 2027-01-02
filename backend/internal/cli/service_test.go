package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestServiceStatusJSON(t *testing.T) {
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("requires a user service platform")
	}
	cfg := setConfigEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	srv := serveProbeServer(t, cfg.dataDir, 0)
	writeRunFileFor(t, cfg, srv)
	deps, started := serveCommandDeps(t)
	deps.CommandOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
		if name == "loginctl" {
			return []byte("no"), nil
		}
		t.Fatalf("unexpected manager query %s %v", name, args)
		return nil, nil
	}
	out, _, err := executeCLI(t, deps, "service", "status", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var st serviceStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(cfg.runFile))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(filepath.Join(dir, "data") + "\x00" + filepath.Join(dir, "running.json")))
	if !strings.HasSuffix(st.Name, fmt.Sprintf("-%x", sum[:4])) || st.Installed || st.Loaded || st.Daemon.State != stateReady || st.Daemon.PID != os.Getpid() || len(*started) != 0 {
		t.Fatalf("status: %s, starts: %v", out, *started)
	}
}

func TestServiceStatusManagers(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix home paths")
	}
	for _, tc := range []struct {
		name, platform, marker, fragment, active string
		loaded, wantErr                          bool
	}{
		{"foreign", "linux", "# custom", "", "", false, false},
		{"conflict", "linux", serviceMarker, "/other/unit", "", false, false},
		{"running", "linux", serviceMarker, "", "active", true, false},
		{"offline", "linux", serviceMarker, "", "inactive", false, false},
		{"unknown", "linux", serviceMarker, "", "bus unavailable", false, true},
		{"legacy-incomplete", "darwin", serviceMarker, "", "", false, false},
		{"loaded", "darwin", serviceMarker, "", "loaded", true, false},
		{"unloaded", "darwin", serviceMarker, "", "Could not find service", false, false},
		{"failed", "darwin", serviceMarker, "", "permission denied", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("AO_DATA_DIR", filepath.Join(home, ".ao", "data"))
			t.Setenv("AO_RUN_FILE", filepath.Join(home, ".ao", "running.json"))
			t.Setenv("XDG_CONFIG_HOME", home)
			file := filepath.Join(home, "systemd", "user", "agent-orchestrator-serve.service")
			if tc.platform == "darwin" {
				file = filepath.Join(home, "Library", "LaunchAgents", "dev.agent-orchestrator.serve.plist")
			}
			if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
				t.Fatal(err)
			}
			deps, _ := serveCommandDeps(t)
			content := []byte(tc.marker)
			if tc.platform == "darwin" && tc.marker == serviceMarker {
				if tc.name == "legacy-incomplete" {
					content = renderMacServicePlist(macServiceSpec{status: serviceStatus{Name: "dev.agent-orchestrator.serve"}, args: []string{"/tmp/ao-under-test", "serve", "--foreground"}})
				} else {
					c := commandContext{deps: deps}
					spec, err := c.macServiceSpec(0)
					if err != nil {
						t.Fatal(err)
					}
					content = renderMacServicePlist(spec)
				}
			}
			if err := os.WriteFile(file, content, 0600); err != nil {
				t.Fatal(err)
			}
			deps.CommandOutput = func(_ context.Context, name string, args ...string) ([]byte, error) {
				if name == "loginctl" {
					return []byte("no"), nil
				}
				if tc.name == "foreign" || tc.name == "legacy-incomplete" {
					t.Fatal("queried foreign service")
				}
				if name == "launchctl" && strings.Join(args, " ") == fmt.Sprintf("print gui/%d/dev.agent-orchestrator.serve", os.Getuid()) {
					if tc.loaded {
						return []byte("path = " + file + "\n"), nil
					}
					return []byte(tc.active), errors.New("query failed")
				}
				if name == "systemctl" {
					switch strings.Join(args, " ") {
					case "--user show -p FragmentPath --value agent-orchestrator-serve.service":
						if tc.fragment != "" {
							return []byte(tc.fragment), nil
						}
						return []byte(file), nil
					case "--user is-active agent-orchestrator-serve.service":
						return []byte(tc.active), nil
					case "--user is-enabled agent-orchestrator-serve.service":
						return []byte("enabled"), nil
					}
				}
				t.Fatalf("unexpected command %s %v", name, args)
				return nil, nil
			}
			c := commandContext{deps: deps}
			st, err := c.serviceStatus(t.Context(), tc.platform)
			if (err != nil) != tc.wantErr {
				t.Fatalf("error: %v", err)
			}
			if tc.wantErr {
				return
			}
			if st.File != file || st.Installed != (tc.name != "foreign" && tc.name != "legacy-incomplete") || st.Loaded != tc.loaded || st.ConflictingUnit != tc.fragment {
				t.Fatalf("status: %+v", st)
			}
			if tc.platform == "linux" {
				if st.Linger == nil || *st.Linger {
					t.Fatal("missing linger warning")
				}
				if tc.active == "" && st.Enabled != nil {
					t.Fatal("attributed foreign state")
				}
				if tc.active != "" && (st.Enabled == nil || !*st.Enabled) {
					t.Fatal("missing enabled state")
				}
			}
		})
	}
}
