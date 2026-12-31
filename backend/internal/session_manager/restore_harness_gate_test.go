package sessionmanager

import (
	"context"
	"sync"
	"testing"

	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
)

// Model an activation requesting exclusive access between the worker launch
// and the reviewer's same-harness launch. No wall-clock sleeps or goroutines.
type restoreActivationGate struct {
	mu                 sync.RWMutex
	acquired, released int
}

func (g *restoreActivationGate) TryBeginHarnessUse(domain.AgentHarness) (func(), error) {
	g.mu.RLock()
	g.acquired++
	return func() { g.released++; g.mu.RUnlock() }, nil
}

type activatingRestoreReviewer struct {
	fakeReviewerTerminator
	gate      *restoreActivationGate
	store     *fakeStore
	activated bool
}

func (r *activatingRestoreReviewer) RestoreReviewer(_ context.Context, id domain.SessionID) (bool, error) {
	// Activation must be possible only after the worker's durable relaunch.
	if r.store.sessions[id].IsTerminated || !r.gate.mu.TryLock() {
		return false, ErrHarnessInstallActive
	}
	r.activated = true
	r.gate.mu.Unlock()
	release, err := r.gate.TryBeginHarnessUse(domain.HarnessCodex)
	if err != nil {
		return false, err
	}
	defer release()
	return true, nil
}

func TestRestoreReleasesHarnessBeforeSameHarnessReviewer(t *testing.T) {
	m, st, _, _ := newManager()
	st.sessions["mer-1"] = domain.SessionRecord{
		ID: "mer-1", ProjectID: "mer", Kind: domain.KindWorker, Harness: domain.HarnessCodex, IsTerminated: true,
		Metadata: domain.SessionMetadata{WorkspacePath: "/ws/mer-1", Branch: "b", AgentSessionID: "agent-x", Prompt: "continue"},
	}
	gate := &restoreActivationGate{}
	reviewer := &activatingRestoreReviewer{gate: gate, store: st}
	m.SetHarnessUseGate(gate)
	m.SetReviewerTerminator(reviewer)
	if _, err := m.RestoreWithMode(ctx, "mer-1"); err != nil {
		t.Fatal(err)
	}
	if !reviewer.activated {
		t.Fatal("activation cannot acquire the worker launch gate before reviewer restore")
	}
	if gate.acquired != 2 || gate.released != 2 {
		t.Fatalf("leases acquired/released = %d/%d, want 2/2", gate.acquired, gate.released)
	}
}

func TestRestoreHarnessLeaseReleasedOnEarlyReturn(t *testing.T) {
	m, st, _, _ := newManager()
	st.sessions["mer-1"] = domain.SessionRecord{ID: "mer-1", ProjectID: "mer", Harness: domain.HarnessCodex}
	gate := &restoreActivationGate{}
	m.SetHarnessUseGate(gate)
	if _, err := m.RestoreWithMode(ctx, "mer-1"); err == nil {
		t.Fatal("expected restore of live worker to fail")
	}
	if gate.acquired != 1 || gate.released != 1 {
		t.Fatalf("leases acquired/released = %d/%d, want 1/1", gate.acquired, gate.released)
	}
	if !gate.mu.TryLock() {
		t.Fatal("early return leaked launch gate")
	}
	gate.mu.Unlock()
}
