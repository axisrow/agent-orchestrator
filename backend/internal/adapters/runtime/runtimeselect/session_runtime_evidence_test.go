package runtimeselect

import (
	"context"
	"errors"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type evidenceBackend struct {
	fakeBackend
	ref   ports.FencedRuntimeRef
	calls int
}

func (f *evidenceBackend) ObserveSessionRuntimeEvidence(_ context.Context, ref ports.FencedRuntimeRef) (ports.RuntimeFacts, bool, error) {
	f.ref = ref
	f.calls++
	return ports.RuntimeFacts{Runtime: ports.ProbeAlive, Workload: ports.ProbeAlive}, true, nil
}

func TestHybridSessionRuntimeEvidenceRoutesOnlyDirectNamespace(t *testing.T) {
	legacy := &restartableFakeBackend{}
	direct := &evidenceBackend{}
	rt := newHybridRuntime(legacy, direct, nil, "macOS")
	ref := ports.FencedRuntimeRef{Handle: ports.RuntimeHandle{ID: DirectHandleID("mer-1")}, SessionID: "mer-1", Generation: "launch-current"}
	facts, handled, err := ports.ReadSessionRuntimeEvidence(t.Context(), rt, ref)
	if !handled || err != nil || facts.Runtime != ports.ProbeAlive || direct.calls != 1 || direct.ref.Handle.ID != "mer-1" || direct.ref.SessionID != ref.SessionID || direct.ref.Generation != ref.Generation || len(legacy.calls) != 0 {
		t.Fatalf("direct route = %+v, %v, %v, ref=%+v", facts, handled, err, direct.ref)
	}
	ref.Handle.ID = "mer-1"
	if alive, err := ports.SessionRuntimeIsAlive(t.Context(), rt, ref); err != nil || !alive || len(legacy.calls) != 1 || legacy.calls[0] != "alive" || direct.calls != 1 {
		t.Fatalf("legacy probe changed: alive=%v err=%v legacy=%v direct=%d", alive, err, legacy.calls, direct.calls)
	}
	noEvidence := newHybridRuntime(legacy, &fakeBackend{}, nil, "macOS")
	ref.Handle.ID = DirectHandleID("mer-1")
	if alive, err := ports.SessionRuntimeIsAlive(t.Context(), noEvidence, ref); alive || !errors.Is(err, ports.ErrRuntimeProbeInconclusive) || len(legacy.calls) != 1 {
		t.Fatalf("unavailable direct observer silently fell back: %v, %v", alive, err)
	}
}
