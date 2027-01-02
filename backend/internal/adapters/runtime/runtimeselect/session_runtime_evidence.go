package runtimeselect

import (
	"context"

	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.SessionRuntimeEvidenceObserver = (*hybridRuntime)(nil)

func (r *hybridRuntime) ObserveSessionRuntimeEvidence(ctx context.Context, ref ports.FencedRuntimeRef) (ports.RuntimeFacts, bool, error) {
	if !IsDirectHandle(ref.Handle.ID) {
		return ports.RuntimeFacts{}, false, nil // ordinary legacy probe unchanged
	}
	backend, raw := r.route(ref.Handle)
	ref.Handle = raw
	observer, ok := backend.(ports.SessionRuntimeEvidenceObserver)
	if !ok {
		return ports.RuntimeFacts{Runtime: ports.ProbeFailed, Workload: ports.ProbeFailed}, true, ports.ErrRuntimeProbeInconclusive
	}
	facts, handled, err := observer.ObserveSessionRuntimeEvidence(ctx, ref)
	if !handled {
		// A persisted direct handle must never fall back to a name-based
		// liveness check when its exact evidence contract is unavailable.
		return ports.RuntimeFacts{Runtime: ports.ProbeFailed, Workload: ports.ProbeFailed}, true, ports.ErrRuntimeProbeInconclusive
	}
	return facts, true, err
}
