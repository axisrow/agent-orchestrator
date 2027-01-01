package reaper

import (
	"context"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

type directEvidenceRuntime struct {
	fakeRuntime
	facts                                   ports.RuntimeFacts
	err                                     error
	ref                                     ports.FencedRuntimeRef
	legacyRuntimeCalls, legacyWorkloadCalls int
}

func (r *directEvidenceRuntime) ObserveSessionRuntimeEvidence(_ context.Context, ref ports.FencedRuntimeRef) (ports.RuntimeFacts, bool, error) {
	r.ref = ref
	return r.facts, true, r.err
}
func (r *directEvidenceRuntime) IsAlive(context.Context, ports.RuntimeHandle) (bool, error) {
	r.legacyRuntimeCalls++
	return false, nil
}
func (r *directEvidenceRuntime) IsSupervisedProcessAlive(context.Context, ports.RuntimeHandle, ports.SupervisedProcessRef) (bool, error) {
	r.legacyWorkloadCalls++
	return false, nil
}

func TestReaperUsesSingleDirectGenerationEvidence(t *testing.T) {
	session := probableSession("mer-1")
	session.Metadata.RuntimeHandleID = "ptyhost-v1:mer-1"
	session.Metadata.RuntimeLaunchID = "launch-1"
	for _, tc := range []struct {
		name                      string
		facts                     ports.RuntimeFacts
		err                       error
		wantRuntime, wantWorkload ports.ProbeResult
	}{
		{"registry missing", ports.RuntimeFacts{Runtime: ports.ProbeFailed, Workload: ports.ProbeFailed}, ports.ErrRuntimeProbeInconclusive, ports.ProbeFailed, ports.ProbeFailed},
		{"positive runtime, unknown child", ports.RuntimeFacts{Runtime: ports.ProbeAlive, Workload: ports.ProbeFailed}, nil, ports.ProbeAlive, ports.ProbeFailed},
		{"owned genuine child exit", ports.RuntimeFacts{Runtime: ports.ProbeAlive, Workload: ports.ProbeDead}, nil, ports.ProbeAlive, ports.ProbeDead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lcm := &fakeLCM{}
			rt := &directEvidenceRuntime{facts: tc.facts, err: tc.err}
			if err := New(lcm, fakeSessions{rows: []domain.SessionRecord{session}}, rt, Config{Logger: quietLogger()}).Tick(t.Context()); err != nil {
				t.Fatal(err)
			}
			got := lcm.observed[session.ID]
			if got.Runtime != tc.wantRuntime || got.Workload != tc.wantWorkload || got.LaunchID != session.Metadata.RuntimeLaunchID || rt.ref.Handle.ID != session.Metadata.RuntimeHandleID || rt.ref.SessionID != session.ID || rt.ref.Generation != session.Metadata.RuntimeLaunchID || rt.legacyRuntimeCalls != 0 || rt.legacyWorkloadCalls != 0 {
				t.Fatalf("direct evidence %+v legacy calls %d/%d ref=%+v", got, rt.legacyRuntimeCalls, rt.legacyWorkloadCalls, rt.ref)
			}
		})
	}
}
