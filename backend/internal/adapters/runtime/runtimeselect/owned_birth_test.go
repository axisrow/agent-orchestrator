package runtimeselect

import (
	"context"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type birthTestBackend struct {
	fakeBackend
	refs    []ports.FencedRuntimeRef
	receipt ports.OwnedRuntimeBirth
}

func (b *birthTestBackend) ReadOwnedRuntimeBirth(_ context.Context, ref ports.FencedRuntimeRef) (ports.OwnedRuntimeBirth, bool) {
	b.refs = append(b.refs, ref)
	return b.receipt, true
}

func TestOwnedRuntimeBirthDirectRouteOnly(t *testing.T) {
	receipt := ports.OwnedRuntimeBirth{Scope: ports.RuntimeBirthScope{HostID: "host", DaemonIncarnation: "daemon", DatabaseIncarnation: "db"}, SessionID: "worker", HandleID: "worker", Generation: "launch", PID: 42, Address: "127.0.0.1:1234", Start: "birth"}
	legacy := &birthTestBackend{receipt: receipt}
	direct := &birthTestBackend{receipt: receipt}
	r := newHybridRuntime(legacy, direct, nil, "fixture")
	ref := ports.FencedRuntimeRef{SessionID: "worker", Handle: ports.RuntimeHandle{ID: DirectHandleID("worker")}, Generation: "launch"}
	b, ok := r.ReadOwnedRuntimeBirth(t.Context(), ref)
	if !ok || b.HandleID != ref.Handle.ID || b.Start != "birth" || b.Scope != receipt.Scope || len(direct.refs) != 1 || direct.refs[0].Handle.ID != "worker" || len(legacy.refs) != 0 {
		t.Fatalf("receipt %+v ok=%v direct=%+v legacy=%+v", b, ok, direct.refs, legacy.refs)
	}
	for _, handle := range []string{"worker", DirectHandleID("foreign")} {
		bad := ref
		bad.Handle.ID = handle
		if _, ok := r.ReadOwnedRuntimeBirth(t.Context(), bad); ok {
			t.Fatalf("wrong handle %q accepted", handle)
		}
	}
	if len(legacy.refs) != 0 || len(direct.refs) != 1 {
		t.Fatal("wrong namespace reached a reader")
	}
	direct.receipt.Generation = "other"
	if _, ok := r.ReadOwnedRuntimeBirth(t.Context(), ref); ok {
		t.Fatal("foreign generation receipt accepted")
	}
	unsupported := newHybridRuntime(legacy, &fakeBackend{}, nil, "fixture")
	if _, ok := unsupported.ReadOwnedRuntimeBirth(t.Context(), ref); ok || len(legacy.refs) != 0 {
		t.Fatal("unsupported direct receipt fell back")
	}
}
