package activity

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/aoagents/agent-orchestrator/backend/internal/adapters/agent/codex"
	"github.com/aoagents/agent-orchestrator/backend/internal/domain"
	"github.com/aoagents/agent-orchestrator/backend/internal/ports"
)

// The turn-failure observer carries the sanitized failure fact (fork issue
// #498) on an error-ended turn: the journal read it just performed IS the one
// diagnostic, so its outcome rides the signal. A completed turn — even one
// whose reply quotes an error — is not a failure and records no fact.
func TestTurnFailureObserverCarriesFailureFact(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond)

	t.Run("unseen 429 variant is identified", func(t *testing.T) {
		_, signal := pollOnce(t, now, rolloutRecord(now.Add(-time.Second),
			`{"type":"task_complete","turn_id":"t","error":{"message":"upstream rejected: status 429, variant unseen"}}`))
		fact := signal.TurnFailure
		if fact == nil {
			t.Fatal("an error-ended turn carried no failure fact")
		}
		if fact.Source != domain.TurnFailureSourceTranscript || fact.Status != domain.TurnDiagIdentified || fact.Code != 429 {
			t.Fatalf("fact = %+v, want transcript source with a parsed 429", fact)
		}
		if !fact.At.Equal(now.Add(-time.Second)) {
			t.Fatalf("fact dated %v, want the turn end", fact.At)
		}
	})

	t.Run("unknown non-429 error stays unknown", func(t *testing.T) {
		_, signal := pollOnce(t, now, rolloutRecord(now.Add(-time.Second),
			`{"type":"task_complete","turn_id":"t","error":{"message":"the provider signed itself out"}}`))
		fact := signal.TurnFailure
		if fact == nil || fact.Status != domain.TurnDiagUnknown || fact.Code != 0 {
			t.Fatalf("fact = %+v, want unknown with no code", fact)
		}
	})

	t.Run("completed turn with quoted error text records no fact", func(t *testing.T) {
		_, signal := pollOnce(t, now, rolloutRecord(now.Add(-time.Second),
			`{"type":"task_complete","turn_id":"t","last_agent_message":"the earlier turn said: status 429"}`))
		if signal.TurnFailure != nil {
			t.Fatalf("a completed turn recorded a failure fact: %+v", signal.TurnFailure)
		}
	})
}

func pollOnce(t *testing.T, now time.Time, endRecord string) (*fakeSink, ports.ActivitySignal) {
	t.Helper()
	rollout := filepath.Join(t.TempDir(), "rollout-2026-10-18T10-00-00-0199a1b2-c3d4-7e5f-8a9b-0c1d2e3f4a5b.jsonl")
	if err := os.WriteFile(rollout, []byte(startedTurn(now.Add(-2*time.Second))+endRecord), 0o600); err != nil {
		t.Fatal(err)
	}
	sink := &fakeSink{}
	observer := NewTurnFailureObserver(
		fakeTurnFailureSessions{rows: []domain.TurnFailureCandidate{{
			ID:                   "ao-1",
			Harness:              domain.HarnessCodex,
			Activity:             domain.Activity{State: domain.ActivityActive, LastActivityAt: now.Add(-3 * time.Second)},
			Revision:             7,
			RuntimeLaunchID:      "launch-1",
			NativeTranscriptPath: rollout,
		}}},
		sink,
		fakeAgents{domain.HarnessCodex: codex.New()},
		TurnFailureConfig{Logger: slog.New(&countingHandler{})},
	)
	if err := observer.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.signals) != 1 {
		t.Fatalf("signals = %d, want 1", len(sink.signals))
	}
	return sink, sink.signals[0]
}
