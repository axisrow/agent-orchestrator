package runtimeselect

import (
	"path/filepath"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty"
	"github.com/aoagents/agent-orchestrator/backend/internal/config"
)

func TestPlatformBackendSelection(t *testing.T) {
	for _, goos := range []string{"linux", "darwin"} {
		for _, mode := range []config.RuntimeBackend{"", config.RuntimeBackendTmux, config.RuntimeBackendNative} {
			t.Run(goos+"/"+string(mode), func(t *testing.T) {
				r, err := newForPlatform(nil, filepath.Join(t.TempDir(), "running.json"), goos, mode)
				if err != nil {
					t.Fatal(err)
				}
				hybrid, ok := r.(*hybridRuntime)
				if !ok || hybrid.RequiresTmuxForNewSessions() != (mode != config.RuntimeBackendNative) {
					t.Fatal(r)
				}
			})
		}
	}
	for _, mode := range []config.RuntimeBackend{"", config.RuntimeBackendNative} {
		r, err := newForPlatform(nil, filepath.Join(t.TempDir(), "running.json"), "windows", mode)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := r.(*conpty.Runtime); !ok {
			t.Fatalf("Windows runtime=%T", r)
		}
	}
	for _, tc := range []struct {
		goos string
		mode config.RuntimeBackend
	}{{"windows", "tmux"}, {"linux", "bogus"}, {"freebsd", "native"}} {
		if _, err := newForPlatform(nil, filepath.Join(t.TempDir(), "running.json"), tc.goos, tc.mode); err == nil {
			t.Fatalf("unsupported choice accepted: %+v", tc)
		}
	}
}
