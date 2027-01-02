package conpty

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/runtime/conpty/ptyregistry"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

var _ ports.SessionRuntimeEvidenceObserver = (*Runtime)(nil)

// ObserveSessionRuntimeEvidence never resolves through Scan, which prunes
// entries and collapses a missing row into absence. This observation does not
// adopt a descriptor, attach to a shell, or repair the registry. A dead-looking
// recovered host remains unproven until an independent durable birth/boot
// witness can establish what happened to that exact generation.
func (r *Runtime) ObserveSessionRuntimeEvidence(ctx context.Context, ref ports.FencedRuntimeRef) (ports.RuntimeFacts, bool, error) {
	fail := func(reason string) (ports.RuntimeFacts, bool, error) {
		return ports.RuntimeFacts{Runtime: ports.ProbeFailed, Workload: ports.ProbeFailed}, true,
			fmt.Errorf("conpty: %s: %w", reason, ports.ErrRuntimeProbeInconclusive)
	}
	if ref.Handle.ID == "" || string(ref.SessionID) != ref.Handle.ID || ref.Generation == "" {
		return fail("persisted runtime identity is incomplete")
	}
	entry, err := persistedSessionRegistryEntry(ctx, ref)
	if err != nil {
		return ports.RuntimeFacts{Runtime: ports.ProbeFailed, Workload: ports.ProbeFailed}, true, err
	}
	before, owned, ok := r.persistedSessionCacheMatches(entry)
	if !ok {
		return fail("persisted runtime and cached descriptor disagree")
	}
	if entry.PtyHostPID <= 0 || !persistedSessionLoopback(entry.PipePath) || !r.pidIsAlive(entry.PtyHostPID) {
		return fail("persisted host process or local address cannot be verified")
	}
	status, hostAlive, err := clientStatusContext(ctx, entry.PipePath)
	if err != nil || !hostAlive || ctx.Err() != nil {
		return fail("persisted host did not return a status receipt")
	}
	// The registry and cached routing descriptor must still name exactly
	// the same generation after the read-only status call. A changed or
	// removed row must not become a WorkloadDead fact via a second lookup.
	after, err := persistedSessionRegistryEntry(ctx, ref)
	if err != nil || after != entry {
		return fail("persisted runtime changed during observation")
	}
	current, stillOwned, ok := r.persistedSessionCacheMatches(after)
	if !ok || current != before || stillOwned != owned || !r.pidIsAlive(after.PtyHostPID) || ctx.Err() != nil {
		return fail("persisted host ownership changed during observation")
	}
	facts := ports.RuntimeFacts{Runtime: ports.ProbeAlive, Workload: ports.ProbeFailed}
	if status.Alive && status.PID > 0 {
		facts.Workload = ports.ProbeAlive
	} else if owned && !status.Alive && status.ExitCode != nil {
		// Preserve the normal positive exit receipt from a currently-owned
		// host. A recovered descriptor alone is not proof of that exit.
		facts.Workload = ports.ProbeDead
	}
	return facts, true, nil
}

func persistedSessionRegistryEntry(ctx context.Context, ref ports.FencedRuntimeRef) (ptyregistry.Entry, error) {
	entries, complete, err := ptyregistry.Read(ctx)
	if err != nil || !complete {
		if errors.Is(err, ptyregistry.ErrRegistryMalformed) {
			return ptyregistry.Entry{}, fmt.Errorf("conpty: persisted registry malformed: %w", ports.ErrRuntimeProbeInconclusive)
		}
		return ptyregistry.Entry{}, fmt.Errorf("conpty: persisted registry unreadable: %w", ports.ErrRuntimeProbeInconclusive)
	}
	var entry ptyregistry.Entry
	found := false
	for _, candidate := range entries {
		if candidate.SessionID != ref.Handle.ID {
			continue
		}
		if found {
			return ptyregistry.Entry{}, fmt.Errorf("conpty: persisted runtime has ambiguous registry entries: %w", ports.ErrRuntimeProbeInconclusive)
		}
		entry, found = candidate, true
	}
	if !found {
		return ptyregistry.Entry{}, fmt.Errorf("conpty: persisted runtime missing from registry: %w", ports.ErrRuntimeProbeInconclusive)
	}
	if entry.LaunchID == "" || entry.LaunchID != ref.Generation {
		return ptyregistry.Entry{}, fmt.Errorf("conpty: persisted registry generation does not match: %w", ports.ErrRuntimeProbeInconclusive)
	}
	return entry, nil
}

func (r *Runtime) persistedSessionCacheMatches(entry ptyregistry.Entry) (*hostSession, bool, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess, exists := r.sessions[entry.SessionID]
	if !exists {
		return nil, false, true // observation only; do not adopt the row
	}
	if sess == nil || sess.addr != entry.PipePath || sess.pid != entry.PtyHostPID || sess.launchID != entry.LaunchID {
		return nil, false, false
	}
	return sess, sess.currentOwner, true
}

func persistedSessionLoopback(address string) bool {
	host, port, err := net.SplitHostPort(address)
	ip := net.ParseIP(host)
	number, portErr := strconv.Atoi(port)
	return err == nil && ip != nil && ip.IsLoopback() && portErr == nil && number > 0 && number <= 65535
}
