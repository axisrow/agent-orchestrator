package ports

import (
	"context"
	"errors"
)

// ErrPersistedSessionRuntimeUnproven identifies an exact-generation direct
// observation that cannot authorize a stopped or resumed session.
var ErrPersistedSessionRuntimeUnproven = errors.New("persisted session runtime unproven")

// SessionRuntimeEvidenceObserver is an optional, nonmutating observation of
// the exact persisted session generation. Direct hosts use it instead of
// inferring death from a missing runtime name or combining separately scoped
// runtime/workload probes. handled=false preserves the existing runtime path
// for namespaces that do not implement this evidence contract.
type SessionRuntimeEvidenceObserver interface {
	ObserveSessionRuntimeEvidence(context.Context, FencedRuntimeRef) (facts RuntimeFacts, handled bool, err error)
}

// ReadSessionRuntimeEvidence normalizes an optional exact-generation probe.
func ReadSessionRuntimeEvidence(ctx context.Context, runtime any, ref FencedRuntimeRef) (RuntimeFacts, bool, error) {
	observer, ok := runtime.(SessionRuntimeEvidenceObserver)
	if !ok {
		return RuntimeFacts{}, false, nil
	}
	facts, handled, err := observer.ObserveSessionRuntimeEvidence(ctx, ref)
	if !handled {
		return RuntimeFacts{}, false, nil
	}
	if err != nil {
		return RuntimeFacts{Runtime: ProbeFailed, Workload: ProbeFailed}, true, err
	}
	if facts.Runtime != ProbeAlive && facts.Runtime != ProbeDead {
		return RuntimeFacts{Runtime: ProbeFailed, Workload: ProbeFailed}, true, ErrRuntimeProbeInconclusive
	}
	if facts.Runtime != ProbeAlive || (facts.Workload != ProbeAlive && facts.Workload != ProbeDead) {
		facts.Workload = ProbeFailed
	}
	return facts, true, nil
}

// SessionRuntimeIsAlive retains the generic liveness contract for unsupported
// or legacy namespaces. An incomplete direct-host observation is an error,
// not permission to release/relaunch the persisted session.
func SessionRuntimeIsAlive(ctx context.Context, runtime interface {
	IsAlive(context.Context, RuntimeHandle) (bool, error)
}, ref FencedRuntimeRef) (bool, error) {
	facts, handled, err := ReadSessionRuntimeEvidence(ctx, runtime, ref)
	if !handled {
		return runtime.IsAlive(ctx, ref.Handle)
	}
	if err != nil {
		return false, errors.Join(ErrPersistedSessionRuntimeUnproven, err)
	}
	if facts.Runtime == ProbeAlive && facts.Workload != ProbeAlive && facts.Workload != ProbeDead {
		return false, errors.Join(ErrPersistedSessionRuntimeUnproven, ErrRuntimeProbeInconclusive)
	}
	return facts.Runtime == ProbeAlive, nil
}
