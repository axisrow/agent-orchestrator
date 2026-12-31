package runtimeselect

import (
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// TestIsDirectHandleMatchesRoute pins the read-only predicate other packages
// use to the routing the hybrid runtime itself performs.
func TestIsDirectHandleMatchesRoute(t *testing.T) {
	runtime := newHybridRuntime(&fakeBackend{}, &fakeBackend{}, nil, "macOS")
	for _, handle := range []string{DirectHandleID("session-1"), directHandlePrefix, "session-1", "ptyhost-v", ""} {
		backend, _ := runtime.route(ports.RuntimeHandle{ID: handle})
		if direct := backend == runtime.direct; IsDirectHandle(handle) != direct {
			t.Errorf("IsDirectHandle(%q) = %v, but route() uses the %s backend", handle, IsDirectHandle(handle),
				map[bool]string{true: "direct", false: "legacy"}[direct])
		}
	}
}
